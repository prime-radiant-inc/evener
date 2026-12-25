import "fake-indexeddb/auto";
import { AppwireClient, type ThreadReadResponse } from "@evener/appwire-client";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeSocket } from "@evener/appwire-client/testing/fakeSocket";
import { LegacyHistorySocket } from "@evener/appwire-client/testing/legacyHistorySocket";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { setTranscriptCachePortForTests, settleOutlineWritesForTests } from "./outlineTranscriptSync";
import { holdCachedOpenDeadline } from "./testing/cachedOpenDeadline";
import {
  acquireBackgroundThread,
  backgroundTranscriptSnapshotForTests,
  installHydrationRetrySchedulerForTests,
  previewCachedThread,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { flushIndexedDBUntil, mutationReceipt, readResponse } from "./threadsSessionActionsTestUtils";

let cache: IndexedDBTranscriptCachePort;
beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `background-scheduling-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});
afterEach(() => {
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});

// Ordinary final retirement performs a fresh read. Respond only in finally,
// after all original occupancy, cancellation and fairness observations.
function answerFinalReads(socket: FakeSocket): void {
  const send = socket.send.bind(socket);
  vi.spyOn(socket, "send").mockImplementation((data) => {
    send(data);
    const frame = JSON.parse(data) as {
      id?: number;
      method?: string;
      params?: { ref?: string; requestGeneration?: number };
    };
    if (frame.method === "thread/read" && typeof frame.id === "number") {
      queueMicrotask(() =>
        socket.receive({
          id: frame.id,
          result: {
            ...currentRead(frame.params?.ref ?? "local:one"),
            requestGeneration: frame.params?.requestGeneration,
          },
        }),
      );
    }
  });
}

function threadReadRequests(socket: FakeSocket): Array<{ id: number; ref: string; requestGeneration?: number }> {
  return socket.sent
    .map(
      (frame) =>
        JSON.parse(frame) as { id?: number; method?: string; params?: { ref?: string; requestGeneration?: number } },
    )
    .filter(
      (frame): frame is { id: number; method: string; params: { ref: string; requestGeneration?: number } } =>
        frame.method === "thread/read" && typeof frame.id === "number" && typeof frame.params?.ref === "string",
    )
    .map(({ id, params }) => ({ id, ref: params.ref, requestGeneration: params.requestGeneration }));
}

async function connectRealClientWithSocket(): Promise<{ client: AppwireClient; socket: FakeSocket }> {
  const socket = new LegacyHistorySocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://test/rpc", socketFactory: () => socket });
  const ready = client.connect();
  socket.open();
  await ready;
  connectionStore.getState().connect(client);
  return { client, socket };
}

function observeThreadReadSettlements(client: AppwireClient) {
  const active = new Map<number, string>();
  const starts: Array<{ ref: string; at: number }> = [];
  const settlements: Array<{ ref: string; outcome: "response" | "rejection" }> = [];
  let maximumActive = 0;
  let nextRequest = 0;
  const originalRequest = client.request.bind(client);
  const observedRequest = ((method: string, params: unknown, options?: { timeoutMs?: number }) => {
    const request = originalRequest(method as never, params as never, options) as Promise<unknown>;
    if (method !== "thread/read") return request;
    const ref = (params as { ref: string }).ref;
    const requestId = nextRequest++;
    active.set(requestId, ref);
    starts.push({ ref, at: Date.now() });
    maximumActive = Math.max(maximumActive, active.size);
    void request.then(
      () => {
        active.delete(requestId);
        settlements.push({ ref, outcome: "response" });
      },
      () => {
        active.delete(requestId);
        settlements.push({ ref, outcome: "rejection" });
      },
    );
    return request;
  }) as AppwireClient["request"];
  const spy = vi.spyOn(client, "request").mockImplementation(observedRequest);
  return {
    active,
    starts,
    settlements,
    maximumActive: () => maximumActive,
    restore: () => spy.mockRestore(),
  };
}

describe("background thread claims", () => {
  test("promotion at 49 ms keeps the original cold lookup deadline", async () => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    const ref = "local:slow-open";
    const gate = deferred<void>();
    const lookup = cache.readOutlineWindow.bind(cache);
    const lookups = vi.spyOn(cache, "readOutlineWindow").mockImplementation(async (...args) => {
      await gate.promise;
      return lookup(...args);
    });
    const fake = connectFakeClient();
    fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
    const requests: Array<{ heldSnapshot?: unknown }> = [];
    fake.on("thread/read", (params) => {
      requests.push(params);
      return readResponse(ref);
    });
    const lease = acquireBackgroundThread(ref);
    try {
      await vi.advanceTimersByTimeAsync(49);
      expect(lookups).toHaveBeenCalledTimes(1);
      const promoted = threadsStore.getState().ensureThread(ref);
      await vi.advanceTimersByTimeAsync(0);
      expect(requests).toHaveLength(0);
      await vi.advanceTimersByTimeAsync(1);
      expect(requests).toHaveLength(1);
      expect(requests[0]?.heldSnapshot).toBeUndefined();
      await Promise.all([promoted, lease.ready]);
      const live = threadsStore.getState().threads.get(ref);
      expect(live).toBeDefined();
      gate.resolve();
      await lookups.mock.results[0]?.value;
      expect(lookups).toHaveBeenCalledTimes(1);
      expect(requests).toHaveLength(1);
      expect(threadsStore.getState().threads.get(ref)).toBe(live);
    } finally {
      gate.resolve();
      vi.useRealTimers();
      threadsStore.getState().releaseThread(ref);
      await lease.release();
    }
  });

  test("last owner release cancels a queued real-client read before it can issue", async () => {
    // Keep IndexedDB task scheduling real while faking the protocol clock.
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    const socket = new LegacyHistorySocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://test/rpc", socketFactory: () => socket });
    const ready = client.connect();
    socket.open();
    await ready;
    connectionStore.getState().connect(client);

    const one = acquireBackgroundThread("local:one");
    const two = acquireBackgroundThread("local:two");
    let third: ReturnType<typeof acquireBackgroundThread> | undefined;
    try {
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(2));
      const firstRequest = threadReadRequests(socket)[0];
      expect(firstRequest).toBeDefined();
      third = acquireBackgroundThread("local:three");
      await vi.waitFor(() =>
        expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toContain("local:three"),
      );
      await third.release();
      expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).not.toContain("local:three");
      socket.receive({
        id: firstRequest!.id,
        result: { ...currentRead(firstRequest!.ref), requestGeneration: firstRequest!.requestGeneration },
      });
      await one.ready;
      expect(threadReadRequests(socket).map(({ ref }) => ref)).toEqual(["local:one", "local:two"]);
      expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(1);
    } finally {
      answerFinalReads(socket);
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all([one.release(), two.release(), third?.release()]);
      client.close();
      vi.useRealTimers();
    }
  });

  test("issued reads retain both client slots through the deadline, then healthy work proceeds", async () => {
    // Keep IndexedDB task scheduling real while faking the protocol clock.
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    const { client, socket } = await connectRealClientWithSocket();
    const requests = observeThreadReadSettlements(client);
    const first = acquireBackgroundThread("local:deadline-one");
    const second = acquireBackgroundThread("local:deadline-two");
    const healthy = acquireBackgroundThread("local:deadline-healthy");
    try {
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(2));
      await vi.waitFor(() =>
        expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toContain("local:deadline-healthy"),
      );
      expect(requests.starts.map(({ ref }) => ref)).toEqual(["local:deadline-one", "local:deadline-two"]);
      expect(requests.active.size).toBe(2);
      expect(requests.maximumActive()).toBe(2);

      await Promise.all([first.release(), second.release()]);
      expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(2);
      expect(requests.active.size).toBe(2);
      expect(threadReadRequests(socket)).toHaveLength(2);

      await vi.advanceTimersByTimeAsync(20_000);
      const ping = socket.sent
        .map((frame) => JSON.parse(frame) as { id?: number; method?: string })
        .find((frame) => frame.method === "ping" && typeof frame.id === "number");
      expect(ping?.id).toBeDefined();
      socket.receive({ id: ping!.id!, result: {} });

      const earliestDeadline = Math.min(...requests.starts.map(({ at }) => at)) + 30_000;
      const beforeDeadline = earliestDeadline - Date.now() - 1;
      if (beforeDeadline > 0) await vi.advanceTimersByTimeAsync(beforeDeadline);
      expect(requests.active.size).toBe(2);
      expect(requests.settlements).toEqual([]);
      expect(threadReadRequests(socket)).toHaveLength(2);

      await vi.advanceTimersByTimeAsync(1);
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(3));
      expect(requests.settlements.some(({ outcome }) => outcome === "rejection")).toBe(true);
      expect(requests.active.size).toBeLessThanOrEqual(2);
      expect(requests.maximumActive()).toBeLessThanOrEqual(2);
      expect(threadReadRequests(socket).map(({ ref }) => ref)).toEqual([
        "local:deadline-one",
        "local:deadline-two",
        "local:deadline-healthy",
      ]);

      const lastOldDeadline = Math.max(...requests.starts.slice(0, 2).map(({ at }) => at)) + 30_000;
      const untilLastOldDeadline = lastOldDeadline - Date.now();
      if (untilLastOldDeadline > 0) await vi.advanceTimersByTimeAsync(untilLastOldDeadline);
      await vi.waitFor(() =>
        expect(requests.settlements.filter(({ ref }) => ref !== "local:deadline-healthy")).toHaveLength(2),
      );
      for (const abandoned of threadReadRequests(socket).slice(0, 2)) {
        socket.receive({
          id: abandoned.id,
          result: { ...currentRead(abandoned.ref), requestGeneration: abandoned.requestGeneration },
        });
      }
      expect(requests.active.size).toBe(1);
      expect(threadsStore.getState().threads.has("local:deadline-one")).toBe(false);
      expect(threadsStore.getState().threads.has("local:deadline-two")).toBe(false);

      const healthyRead = threadReadRequests(socket)[2]!;
      socket.receive({
        id: healthyRead.id,
        result: { ...currentRead(healthyRead.ref), requestGeneration: healthyRead.requestGeneration },
      });
      await healthy.ready;
      expect(requests.settlements).toContainEqual({ ref: "local:deadline-healthy", outcome: "response" });
      expect(requests.active.size).toBe(0);
      expect(requests.maximumActive()).toBeLessThanOrEqual(2);
    } finally {
      answerFinalReads(socket);
      requests.restore();
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all([first.release(), second.release(), healthy.release()]);
      client.close();
      vi.useRealTimers();
    }
  });

  test("actual client read occupancy stays within two through repeated owner churn", async () => {
    const { client, socket } = await connectRealClientWithSocket();
    const requests = observeThreadReadSettlements(client);
    const leases: Array<ReturnType<typeof acquireBackgroundThread>> = [];
    let current = ["local:churn-0-one", "local:churn-0-two"].map((ref) => acquireBackgroundThread(ref));
    leases.push(...current);
    try {
      for (let round = 0; round < 3; round += 1) {
        const expectedStarts = (round + 1) * 2;
        await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(expectedStarts));
        expect(requests.active.size).toBe(2);
        expect(requests.maximumActive()).toBeLessThanOrEqual(2);
        expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBeLessThanOrEqual(2);

        if (round === 2) {
          for (const request of threadReadRequests(socket).slice(round * 2, expectedStarts)) {
            socket.receive({
              id: request.id,
              result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
            });
          }
          await Promise.all(current.map((lease) => lease.ready));
          expect(requests.active.size).toBe(0);
          break;
        }

        await Promise.all(current.map((lease) => lease.release()));
        const nextRefs = [`local:churn-${round + 1}-one`, `local:churn-${round + 1}-two`];
        current = nextRefs.map((ref) => acquireBackgroundThread(ref));
        leases.push(...current);
        await vi.waitFor(() => {
          const queued = backgroundTranscriptSnapshotForTests().queuedHydrationRefs;
          expect(nextRefs.every((ref) => queued.includes(ref))).toBe(true);
        });
        expect(threadReadRequests(socket)).toHaveLength(expectedStarts);
        expect(requests.active.size).toBe(2);

        const retiredRequests = threadReadRequests(socket).slice(round * 2, expectedStarts);
        socket.receive({
          id: retiredRequests[0]!.id,
          result: { ...currentRead(retiredRequests[0]!.ref), requestGeneration: retiredRequests[0]!.requestGeneration },
        });
        await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(expectedStarts + 1));
        expect(requests.active.size).toBe(2);
        socket.receive({
          id: retiredRequests[1]!.id,
          result: { ...currentRead(retiredRequests[1]!.ref), requestGeneration: retiredRequests[1]!.requestGeneration },
        });
        await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(expectedStarts + 2));
        expect(requests.active.size).toBe(2);
        expect(requests.maximumActive()).toBeLessThanOrEqual(2);
        expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBeLessThanOrEqual(2);
        for (const { ref } of requests.starts.slice(round * 2, expectedStarts)) {
          expect(threadsStore.getState().threads.has(ref)).toBe(false);
        }
      }
      expect(requests.starts.map(({ ref }) => ref)).toEqual([
        "local:churn-0-one",
        "local:churn-0-two",
        "local:churn-1-one",
        "local:churn-1-two",
        "local:churn-2-one",
        "local:churn-2-two",
      ]);
    } finally {
      answerFinalReads(socket);
      requests.restore();
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all(leases.map((lease) => lease.release()));
      client.close();
    }
  });

  test("reacquisition gets a fresh real-client read while the retired request still owns its slot", async () => {
    const { client, socket } = await connectRealClientWithSocket();
    const retired = acquireBackgroundThread("local:reacquire");
    let replacement: ReturnType<typeof acquireBackgroundThread> | undefined;
    try {
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(1));
      const first = threadReadRequests(socket)[0]!;
      await retired.release();
      replacement = acquireBackgroundThread("local:reacquire");

      await vi.waitFor(() => expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(2));
      // Main's subscription change lets a fresh acquisition supersede the
      // departed holder's pending membership without waiting for its response.
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(2));
      const retiredRead = { ...currentRead(first.ref), requestGeneration: first.requestGeneration };
      retiredRead.overlay![0]!.item.text = "retired snapshot";
      socket.receive({ id: first.id, result: retiredRead });
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(2));
      await vi.waitFor(() => expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(1));
      const second = threadReadRequests(socket)[1]!;
      expect(second.ref).toBe(first.ref);
      expect(threadsStore.getState().threads.has(first.ref)).toBe(false);
      const replacementRead = { ...currentRead(second.ref), requestGeneration: second.requestGeneration };
      replacementRead.overlay![0]!.item.text = "replacement snapshot";
      socket.receive({ id: second.id, result: replacementRead });
      await replacement.ready;
      expect(
        threadsStore
          .getState()
          .threads.get(second.ref)
          ?.turns.flatMap((turn) => turn.items)
          .some((item) => item.text === "replacement snapshot"),
      ).toBe(true);
    } finally {
      answerFinalReads(socket);
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all([retired.release(), replacement?.release()]);
      client.close();
    }
  });

  test("same-ref background claimants share one real read until the last owner releases", async () => {
    const { client, socket } = await connectRealClientWithSocket();
    const requests = observeThreadReadSettlements(client);
    const first = acquireBackgroundThread("local:shared-read");
    const second = acquireBackgroundThread("local:shared-read");
    try {
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(1));
      expect(requests.starts.map(({ ref }) => ref)).toEqual(["local:shared-read"]);
      expect(requests.active.size).toBe(1);
      await first.release();
      expect(requests.active.size).toBe(1);
      expect(threadReadRequests(socket)).toHaveLength(1);

      const request = threadReadRequests(socket)[0]!;
      socket.receive({
        id: request.id,
        result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
      });
      await second.ready;
      expect(threadsStore.getState().threads.has("local:shared-read")).toBe(true);
      expect(requests.settlements).toEqual([{ ref: "local:shared-read", outcome: "response" }]);
      expect(threadReadRequests(socket)).toHaveLength(1);
    } finally {
      answerFinalReads(socket);
      requests.restore();
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all([first.release(), second.release()]);
      client.close();
    }
  });

  test("a paced retry cannot starve ready real reads or exceed the request cap", async () => {
    const retryCallbacks: Array<() => void> = [];
    const restoreRetryScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
      retryCallbacks.push(retry);
      return () => {};
    });
    const { client, socket } = await connectRealClientWithSocket();
    const requests = observeThreadReadSettlements(client);
    const leases: Array<ReturnType<typeof acquireBackgroundThread>> = [];
    try {
      const retrying = acquireBackgroundThread("local:retry-fairness");
      leases.push(retrying);
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(1));
      const initial = threadReadRequests(socket)[0]!;
      socket.receive({ id: initial.id, error: { code: -32000, message: "temporary read failure" } });
      await retrying.ready;
      await vi.waitFor(() => expect(retryCallbacks).toHaveLength(1));

      const occupying = acquireBackgroundThread("local:retry-occupying");
      leases.push(occupying);
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(2));
      retryCallbacks[0]!();
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(3));
      expect(requests.starts.map(({ ref }) => ref)).toEqual([
        "local:retry-fairness",
        "local:retry-occupying",
        "local:retry-fairness",
      ]);

      const healthy = acquireBackgroundThread("local:retry-healthy");
      leases.push(healthy);
      await vi.waitFor(() =>
        expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toContain("local:retry-healthy"),
      );
      const firstRetry = threadReadRequests(socket)[2]!;
      socket.receive({ id: firstRetry.id, error: { code: -32000, message: "retry still failing" } });
      await vi.waitFor(() => expect(retryCallbacks).toHaveLength(2));
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(4));
      expect(threadReadRequests(socket)[3]?.ref).toBe("local:retry-healthy");
      expect(requests.active.size).toBe(2);
      expect(requests.maximumActive()).toBeLessThanOrEqual(2);

      retryCallbacks[1]!();
      await vi.waitFor(() =>
        expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toContain("local:retry-fairness"),
      );
      const nextHealthy = acquireBackgroundThread("local:retry-next-healthy");
      leases.push(nextHealthy);
      await vi.waitFor(() =>
        expect(backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toContain("local:retry-next-healthy"),
      );

      const occupyingRead = threadReadRequests(socket)[1]!;
      socket.receive({
        id: occupyingRead.id,
        result: { ...currentRead(occupyingRead.ref), requestGeneration: occupyingRead.requestGeneration },
      });
      await occupying.ready;
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(5));
      expect(threadReadRequests(socket)[4]?.ref).toBe("local:retry-fairness");
      const secondRetry = threadReadRequests(socket)[4]!;
      socket.receive({ id: secondRetry.id, error: { code: -32000, message: "retry failed again" } });
      await vi.waitFor(() => expect(retryCallbacks).toHaveLength(3));
      await vi.waitFor(() => expect(threadReadRequests(socket)).toHaveLength(6));
      expect(threadReadRequests(socket)[5]?.ref).toBe("local:retry-next-healthy");
      expect(requests.starts.map(({ ref }) => ref)).toEqual([
        "local:retry-fairness",
        "local:retry-occupying",
        "local:retry-fairness",
        "local:retry-healthy",
        "local:retry-fairness",
        "local:retry-next-healthy",
      ]);
      expect(requests.active.size).toBe(2);
      expect(requests.maximumActive()).toBeLessThanOrEqual(2);
      expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(2);

      for (const request of [threadReadRequests(socket)[3]!, threadReadRequests(socket)[5]!]) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all([healthy.ready, nextHealthy.ready]);
      expect(requests.settlements).toContainEqual({ ref: "local:retry-healthy", outcome: "response" });
      expect(requests.settlements).toContainEqual({ ref: "local:retry-next-healthy", outcome: "response" });
    } finally {
      answerFinalReads(socket);
      requests.restore();
      for (const request of threadReadRequests(socket)) {
        socket.receive({
          id: request.id,
          result: { ...currentRead(request.ref), requestGeneration: request.requestGeneration },
        });
      }
      await Promise.all(leases.map((lease) => lease.release()));
      client.close();
      restoreRetryScheduler();
    }
  });

  async function queueForRecovery(storage: MutationOutboxIndexedDB, ref: string) {
    await storage.enqueueIntent({
      targetRef: ref,
      method: "turn/queue",
      payload: { ref, input: [{ type: "text", text: ref }] },
      attachments: [],
      optimisticDisplay: { text: ref },
    });
  }

  test("an offline preview cannot release a queued send before history confirmation", async () => {
    holdCachedOpenDeadline();
    const ref = "local:offline";
    const storage = new MutationOutboxIndexedDB({ databaseName: crypto.randomUUID() });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient();
    fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
    fake.on("thread/read", () => readResponse(ref));
    const store = threadsStore.getState();
    await store.ensureThread(ref);
    await settleOutlineWritesForTests();
    store.releaseThread(ref);
    fake.emitStateChange("reconnecting");
    await previewCachedThread(ref);
    expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("");
    await queueForRecovery(storage, ref);
    const confirm = deferred<void>();
    const requests: Array<{ heldSnapshot?: unknown }> = [];
    fake.on("thread/read", async (params) => {
      requests.push(params);
      await confirm.promise;
      return { ...readResponse(ref), deltaOnly: true };
    });
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    const sends = () => fake.calls.filter((call) => call.method === "turn/queue");
    fake.emitReady();
    const opening = store.ensureThread(ref);
    releaseCachedThreadPreview(ref);
    await flushIndexedDBUntil(() => requests.length > 0);
    expect(sends()).toHaveLength(0);
    confirm.resolve();
    await opening;
    await flushIndexedDBUntil(() => sends().length > 0);
    expect(requests.map((read) => read.heldSnapshot)).toEqual([readResponse(ref).snapshot]);
    expect(sends().map((call) => call.params)).toMatchObject([{ ref }]);
  });

  test.each(["before reconnect", "during the read", "after a queue push"])(
    "a message queued %s waits for the open pane's own reconnect read only",
    async (when) => {
      const storage = new MutationOutboxIndexedDB({ databaseName: crypto.randomUUID() });
      setMutationStorageForTests(storage);
      const fake = connectFakeClient();
      fake.on("thread/read", ({ ref }) => readResponse(ref!));
      const store = threadsStore.getState();
      await store.ensureThread("ref_visible");
      await store.watchThread("ref_other");
      fake.emitStateChange("reconnecting");
      if (when === "before reconnect") await queueForRecovery(storage, "ref_visible");

      const visible = deferred<ThreadReadResponse>();
      const other = deferred<ThreadReadResponse>();
      const pending = new Set<string>();
      fake.on("thread/read", ({ ref }) => {
        pending.add(ref!);
        return (ref === "ref_visible" ? visible : other).promise;
      });
      fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
      const sends = () => fake.calls.filter((call) => call.method === "turn/queue");
      fake.emitReady();
      await flushIndexedDBUntil(() => pending.size === 2);
      expect(pending).toEqual(new Set(["ref_visible", "ref_other"]));
      if (when === "during the read") await store.queue("ref_visible", "message");
      expect(sends()).toHaveLength(0);
      visible.resolve(readResponse("ref_visible"));
      if (when === "after a queue push") {
        await flushIndexedDBUntil(() => threadsStore.getState().mutationSnapshotRefs.has("ref_visible"));
        fake.emitNotification({
          method: "thread/queueChanged",
          params: { threadId: "thr_ref_visible", ref: "ref_visible", queue: { revision: 2 } },
        });
        expect(threadsStore.getState().threads.get("ref_visible")?.queue?.revision).toBe(2);
        await store.queue("ref_visible", "message");
      }
      await flushIndexedDBUntil(() => sends().length > 0);
      expect(sends().map((call) => call.params)).toMatchObject([{ ref: "ref_visible" }]);
      const name = crypto.randomUUID();
      other.resolve(readResponse("ref_other", { name }));
      await flushIndexedDBUntil(() => threadsStore.getState().watchedThreads.get("ref_other")?.name === name);
      expect(threadsStore.getState().watchedThreads.get("ref_other")?.name).toBe(name);
      expect(sends()).toHaveLength(1);
    },
  );

  test("reopening a retained thread advances its queued reconnect read without duplicating it", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", ({ ref }) => readResponse(ref!));
    const leases = ["ref_a", "ref_b", "ref_c"].map(acquireBackgroundThread);
    await Promise.all(leases.map((lease) => lease.ready));
    fake.emitStateChange("reconnecting");
    const held = deferred<void>();
    const reads: string[] = [];
    const name = crypto.randomUUID();
    fake.on("thread/read", async ({ ref }) => {
      reads.push(ref!);
      if (ref !== "ref_c") await held.promise;
      return readResponse(ref!, { name });
    });
    fake.emitReady();
    await flushIndexedDBUntil(() => reads.length >= 2);
    expect(reads).toEqual(["ref_a", "ref_b"]);
    const inFlight = threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().ensureThread("ref_c");
    await flushIndexedDBUntil(() => threadsStore.getState().threads.get("ref_c")?.name === name);
    expect(threadsStore.getState().threads.get("ref_c")?.name).toBe(name);
    held.resolve();
    await inFlight;
    await flushIndexedDBUntil(() => backgroundTranscriptSnapshotForTests().networkHydrations === 0);
    expect(backgroundTranscriptSnapshotForTests().networkHydrations).toBe(0);
    expect(reads).toEqual(["ref_a", "ref_b", "ref_c"]);
    await Promise.all(leases.map((lease) => lease.release()));
  });

  test("opening a legacy confirmed session whose bodies were omitted does not duplicate its queued reconnect read", async () => {
    const fake = connectFakeClient();
    const legacy = "ref_legacy";
    const omittedTurns = [
      {
        id: "turn_0",
        status: "completed",
        itemsView: "full",
        version: 1,
        items: [
          {
            id: "item_omitted",
            turnId: "turn_0",
            type: "agentMessage",
            text: "Preview",
            bodyOmitted: true,
            position: { entry: 1, item: 0 },
            transcriptKey: "item_omitted",
            version: 1,
          },
        ],
      },
    ];
    fake.on("thread/read", ({ ref }) =>
      ref === legacy ? readResponse(legacy, { turns: omittedTurns as never }) : readResponse(ref!),
    );
    const leases = ["ref_a", "ref_b", legacy].map(acquireBackgroundThread);
    await Promise.all(leases.map((lease) => lease.ready));
    expect(threadsStore.getState().threads.get(legacy)?.turns[0]?.items[0]?.bodyOmitted).toBe(true);
    fake.emitStateChange("reconnecting");
    const held = deferred<void>();
    const reads: string[] = [];
    fake.on("thread/read", async ({ ref }) => {
      reads.push(ref!);
      if (ref !== legacy) await held.promise;
      return readResponse(ref!);
    });
    fake.emitReady();
    await flushIndexedDBUntil(() => reads.length >= 2);
    expect(reads).toEqual(["ref_a", "ref_b"]);

    const opening = threadsStore.getState().ensureThread(legacy);
    await flushIndexedDBUntil(() => reads.includes(legacy));
    await opening;
    expect(reads.filter((ref) => ref === legacy)).toHaveLength(1);
    held.resolve();
    await flushIndexedDBUntil(() => backgroundTranscriptSnapshotForTests().networkHydrations === 0);
    await flushIndexedDBUntil(() => backgroundTranscriptSnapshotForTests().queuedHydrationRefs.length === 0);
    expect(reads.filter((ref) => ref === legacy)).toHaveLength(1);
    threadsStore.getState().releaseThread(legacy);
    await Promise.all(leases.map((lease) => lease.release()));
  });

  test("ready recovery paces offscreen canonical reads while visible and watched reads stay independent", async () => {
    const storage = new MutationOutboxIndexedDB({
      databaseName: `background-recovery-${crypto.randomUUID()}`,
    });
    for (const ref of ["ref_a", "ref_b", "ref_c"]) await queueForRecovery(storage, ref);
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    const reads: Array<{
      ref: string;
      includeTurns: boolean;
      settled: boolean;
      resolve: () => void;
    }> = [];
    fake.on("thread/read", (params) => {
      if (!params.ref) throw new Error("thread/read test request requires ref");
      const requestGeneration = params.requestGeneration;
      const read = {
        ref: params.ref,
        includeTurns: params.includeTurns !== false,
        settled: false,
        resolve: () => {},
      };
      const response = new Promise<ThreadReadResponse>((resolve) => {
        read.resolve = () => {
          read.settled = true;
          resolve({ ...readResponse(read.ref), requestGeneration });
        };
      });
      reads.push(read);
      return response;
    });
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    const answerNext = async (matches: (read: (typeof reads)[number]) => boolean = () => true) => {
      const next = () => reads.find((read) => !read.settled && matches(read));
      await flushIndexedDBUntil(() => next() !== undefined);
      const read = next();
      expect(read).toBeDefined();
      read!.resolve();
    };
    fake.emitReady();
    await flushIndexedDBUntil(() => reads.length >= 2);
    expect(reads).toHaveLength(2);
    expect(reads.map((read) => read.ref)).toEqual(["ref_a", "ref_b"]);

    const visible = threadsStore.getState().ensureThread("ref_visible");
    await flushIndexedDBUntil(() => reads.some((read) => read.ref === "ref_visible"));
    const watched = threadsStore.getState().watchThread("ref_a", { includeTurns: false });
    await flushIndexedDBUntil(() => reads.some((read) => read.ref === "ref_a" && !read.includeTurns));

    const queuedRefs = () =>
      fake.calls.filter((call) => call.method === "turn/queue").map((call) => (call.params as { ref: string }).ref);
    await answerNext((read) => read.ref === "ref_visible");
    await visible;
    await threadsStore.getState().queue("ref_visible", "new message");
    await flushIndexedDBUntil(() => queuedRefs().length > 0);
    expect(queuedRefs()).toEqual(["ref_visible"]);

    await answerNext((read) => read.ref === "ref_a" && read.includeTurns);
    await answerNext((read) => read.ref === "ref_b" && read.includeTurns);
    await answerNext((read) => read.ref === "ref_c" && read.includeTurns);
    await answerNext((read) => read.ref === "ref_a" && !read.includeTurns);
    await flushIndexedDBUntil(() => queuedRefs().length >= 4);
    expect(queuedRefs().sort()).toEqual(["ref_a", "ref_b", "ref_c", "ref_visible"]);
    await watched;
    expect([...threadsStore.getState().threads.keys()]).toEqual(
      expect.arrayContaining(["ref_a", "ref_b", "ref_c", "ref_visible"]),
    );
    expect(threadsStore.getState().watchedThreads.has("ref_a")).toBe(true);
  });

  test("opening a cold session during queued recovery adopts its queued read", async () => {
    const storage = new MutationOutboxIndexedDB({
      databaseName: `background-cold-open-${crypto.randomUUID()}`,
    });
    for (const ref of ["ref_a", "ref_b", "ref_c"]) await queueForRecovery(storage, ref);
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    const reads: Array<{
      ref: string;
      includeTurns: boolean;
      settled: boolean;
      resolve: () => void;
    }> = [];
    fake.on("thread/read", (params) => {
      if (!params.ref) throw new Error("thread/read test request requires ref");
      const requestGeneration = params.requestGeneration;
      const read = {
        ref: params.ref,
        includeTurns: params.includeTurns !== false,
        settled: false,
        resolve: () => {},
      };
      const response = new Promise<ThreadReadResponse>((resolve) => {
        read.resolve = () => {
          read.settled = true;
          resolve({ ...readResponse(read.ref), requestGeneration });
        };
      });
      reads.push(read);
      return response;
    });
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    try {
      fake.emitReady();
      await flushIndexedDBUntil(() => reads.length >= 2);
      expect(reads.map((read) => read.ref)).toEqual(["ref_a", "ref_b"]);
      await flushIndexedDBUntil(() => backgroundTranscriptSnapshotForTests().queuedHydrationRefs.includes("ref_c"));
      expect(threadsStore.getState().threads.get("ref_c")).toBeUndefined();

      const opening = threadsStore.getState().ensureThread("ref_c");
      await flushIndexedDBUntil(() => reads.some((read) => read.ref === "ref_c"));
      const coldRead = reads.find((read) => read.ref === "ref_c");
      expect(coldRead?.includeTurns).toBe(true);
      coldRead?.resolve();
      await opening;

      reads.find((read) => read.ref === "ref_a" && !read.settled)?.resolve();
      reads.find((read) => read.ref === "ref_b" && !read.settled)?.resolve();
      await flushIndexedDBUntil(() => fake.calls.filter((call) => call.method === "turn/queue").length >= 3);
      expect(reads.filter((read) => read.ref === "ref_c")).toHaveLength(1);
      expect(
        fake.calls
          .filter((call) => call.method === "turn/queue")
          .map((call) => (call.params as { ref: string }).ref)
          .sort(),
      ).toEqual(["ref_a", "ref_b", "ref_c"]);
    } finally {
      threadsStore.getState().releaseThread("ref_c");
      storage.close();
    }
  });
});
