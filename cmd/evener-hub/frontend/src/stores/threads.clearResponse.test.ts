// A thread/clear answer describes the replacement session as it stood when the
// clear ran. These tests deliver it after this page already learned more about
// that session: repeated after a reconnect, or behind the session's own frames.
import "fake-indexeddb/auto";
import type { InitializeResponse, ThreadClearResponse, ThreadReadResponse, Turn } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests, transcriptCacheHubScope } from "./outlineTranscriptSync";
import {
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { clearResponse, flushIndexedDBUntil, flushUntil, readResponse } from "./threadsSessionActionsTestUtils";
import { flushUntilArrived, queueIntent } from "./threadsStopDurabilityTestUtils";
import { MemoryTranscriptCachePort } from "./transcriptCachePort";

const REF = "ref_a";
const CLOSED = "thr_ref_a";
const REPLACEMENT = "thr_cleared";

let storage: MutationOutboxIndexedDB;
let cache: MemoryTranscriptCachePort;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  await deleteMutationDatabase();
  storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  cache = new MemoryTranscriptCachePort();
  setTranscriptCachePortForTests(cache);
});

afterEach(() => {
  resetThreadsStoreForTests();
});

function turn(id: string): Turn {
  return {
    id,
    status: "completed",
    itemsView: "full",
    version: 1,
    items: [
      {
        id: `item_${id}`,
        turnId: id,
        type: "agentMessage",
        text: id,
        transcriptKey: `item_${id}`,
        position: { entry: 1, item: 0 },
        version: 1,
      },
    ],
  };
}

function sessionRead(threadId: string, turnIds: string[]): ThreadReadResponse {
  return {
    ...readResponse(REF, { id: threadId, turns: turnIds.map(turn) }),
    epoch: threadId === CLOSED ? 1 : 2,
    snapshot: { incarnation: threadId, length: turnIds.length },
  };
}

function clearAnswer(params: { clientMutationId: string }, disposition: string): ThreadClearResponse {
  const answer = clearResponse(params, testThread(REF, { id: REPLACEMENT, turns: [] }));
  return { ...answer, receipt: { ...answer.receipt, disposition } };
}

function shown(map: "threads" | "watchedThreads"): { threadId?: string; turns?: string[] } {
  const model = threadsStore.getState()[map].get(REF);
  return { threadId: model?.threadId, turns: model?.turns.map((entry) => entry.id) };
}

async function openedSession(): Promise<FakeClient> {
  const fake = connectReadyFakeClient((client) => {
    client.scriptHandshake({
      serverInfo: { name: "fake", version: "0" },
      protocolVersion: "1",
      sourceId: "fake",
      features: { threadTurnsList: true, historyOutlineV1: true } as InitializeResponse["features"],
    });
  });
  fake.on("thread/read", () => sessionRead(CLOSED, ["before"]));
  await threadsStore.getState().ensureThread(REF);
  await threadsStore.getState().watchThread(REF, { includeTurns: true });
  return fake;
}

async function clearSettled(): Promise<void> {
  await flushUntilArrived(
    "the clear to settle",
    async () => !(await storage.listOutbox(REF)).some((record) => record.method === "thread/clear"),
  );
}

async function loseClearAnswer(fake: FakeClient): Promise<void> {
  fake.on("thread/clear", () => {
    throw new Error("socket lost");
  });
  await threadsStore.getState().clearThread(REF);
  fake.emitStateChange("reconnecting");
}

// The session after the replacement is a second clear made elsewhere.
test.each([REPLACEMENT, "thr_cleared_again"])(
  "a repeated clear answer keeps the held session %s, its rows and its saved copy",
  async (current) => {
    const fake = await openedSession();
    await loseClearAnswer(fake);
    fake.on("thread/read", () => sessionRead(current, ["after"]));
    const answer = deferred<void>();
    fake.on("thread/clear", async (params) => {
      await answer.promise;
      return clearAnswer(params, "replayed");
    });
    fake.emitReady();
    await flushUntilArrived(
      "the replacement's rows and the repeated clear",
      () => shown("threads").threadId === current && fake.calls.filter((c) => c.method === "thread/clear").length === 2,
    );
    const canceled = await storage.enqueueIntent({ ...queueIntent("stopped after the clear"), threadId: current });
    await storage.cancelUnattempted(REF);
    answer.resolve();
    await clearSettled();

    expect(shown("threads")).toEqual({ threadId: current, turns: ["after"] });
    expect(shown("watchedThreads")).toEqual({ threadId: current, turns: ["after"] });
    const saved = await cache.getSessionByRef(transcriptCacheHubScope(), REF);
    expect(saved.session?.items.map((row) => row.transcriptKey)).toEqual(["item_after"]);
    expect((await storage.getOutbox(canceled.clientMutationId))?.state).toBe("canceled");
  },
);

test.each(["applied", "replayed"])(
  "a clear answer (%s) that overtakes a read ends on the replacement's rows, never the closed session's",
  async (disposition) => {
    const fake = await openedSession();
    const answer = deferred<void>();
    fake.on("thread/clear", async (params) => {
      await answer.promise;
      return clearAnswer(params, disposition);
    });
    const clearing = threadsStore.getState().clearThread(REF);
    await flushUntilArrived("the clear to be sent", () => fake.calls.some((c) => c.method === "thread/clear"));

    const overtaken = deferred<void>();
    fake.on("thread/read", async () => {
      await overtaken.promise;
      return sessionRead(CLOSED, ["before"]);
    });
    fake.calls.length = 0;
    fake.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: REPLACEMENT } });
    await flushUntil(() => fake.calls.filter((c) => c.method === "thread/read").length > 0);
    fake.on("thread/read", () => sessionRead(REPLACEMENT, ["after"]));

    const closedSessionShown: string[] = [];
    answer.resolve();
    await clearing;
    const unsubscribe = threadsStore.subscribe(() => {
      for (const map of ["threads", "watchedThreads"] as const)
        if (shown(map).threadId === CLOSED) closedSessionShown.push(map);
    });
    overtaken.resolve();
    await flushUntilArrived(
      "the replacement's rows",
      () => shown("threads").turns?.length === 1 && shown("watchedThreads").turns?.length === 1,
    );
    unsubscribe();

    expect(shown("threads")).toEqual({ threadId: REPLACEMENT, turns: ["after"] });
    expect(shown("watchedThreads")).toEqual({ threadId: REPLACEMENT, turns: ["after"] });
    expect(closedSessionShown).toEqual([]);
  },
);

test("the first clear answer keeps rows the replacement's own frames already delivered", async () => {
  const fake = await openedSession();
  const answer = deferred<void>();
  fake.on("thread/clear", async (params) => {
    await answer.promise;
    return clearAnswer(params, "applied");
  });
  const clearing = threadsStore.getState().clearThread(REF);
  await flushUntilArrived("the clear to be sent", () => fake.calls.some((c) => c.method === "thread/clear"));

  fake.on("thread/read", () => sessionRead(REPLACEMENT, []));
  fake.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: REPLACEMENT } });
  await flushUntilArrived(
    "the empty replacement",
    () => shown("threads").threadId === REPLACEMENT && shown("watchedThreads").threadId === REPLACEMENT,
  );
  const { items, ...live } = turn("live");
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: REPLACEMENT,
      ref: REF,
      bootGeneration: "1",
      epoch: 2,
      snapshot: { incarnation: REPLACEMENT, length: 1 },
      turns: [live as Turn],
      items: items ?? [],
    },
  });
  expect(shown("threads").turns).toEqual(["live"]);

  answer.resolve();
  await clearing;

  expect(shown("threads")).toEqual({ threadId: REPLACEMENT, turns: ["live"] });
  expect(shown("watchedThreads")).toEqual({ threadId: REPLACEMENT, turns: ["live"] });
});

const reads = (fake: FakeClient) => fake.calls.filter((call) => call.method === "thread/read").length;

test.each(["the read", "the connection"])(
  "a repeated clear answer over the closed session settles, empties it and ends on the replacement after %s fails",
  async (failure) => {
    const retries: (() => void)[] = [];
    const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
      retries.push(retry);
      return () => undefined;
    });
    try {
      const fake = await openedSession();
      const answer = deferred<ThreadReadResponse>();
      fake.on("thread/clear", (params) => clearAnswer(params, "replayed"));
      fake.on("thread/read", () => answer.promise);
      const before = reads(fake);
      await threadsStore.getState().clearThread(REF);
      await clearSettled();
      expect(shown("threads")).toEqual({ threadId: REPLACEMENT, turns: [] });
      expect(shown("watchedThreads")).toEqual({ threadId: REPLACEMENT, turns: [] });
      // One for the pane and one for the watch.
      expect(reads(fake) - before).toBe(2);

      if (failure === "the connection") fake.emitStateChange("reconnecting");
      answer.reject(new Error("socket lost"));
      if (failure === "the read") await flushUntilArrived("both retries", () => retries.length === 2);
      fake.on("thread/read", () => sessionRead(REPLACEMENT, ["after"]));
      if (failure === "the connection") fake.emitReady();
      else for (const retry of retries) retry();
      await flushUntilArrived(
        "the replacement's rows",
        () => shown("threads").turns?.length === 1 && shown("watchedThreads").turns?.length === 1,
      );
      expect(shown("threads")).toEqual({ threadId: REPLACEMENT, turns: ["after"] });
      expect(shown("watchedThreads")).toEqual({ threadId: REPLACEMENT, turns: ["after"] });
      // The reads' storage work may not outlive the case.
      await flushIndexedDBUntil(() => false);
    } finally {
      restoreScheduler();
    }
  },
);

test("a repeated clear answer over the closed session drops only that session's canceled rows", async () => {
  const fake = await openedSession();
  const answer = deferred<void>();
  fake.on("thread/clear", async (params) => {
    await answer.promise;
    return clearAnswer(params, "replayed");
  });
  const clearing = threadsStore.getState().clearThread(REF);
  await flushUntilArrived("the clear to be sent", () => fake.calls.some((c) => c.method === "thread/clear"));
  const closed = await storage.enqueueIntent({ ...queueIntent("stopped before the clear"), threadId: CLOSED });
  const kept = await storage.enqueueIntent({ ...queueIntent("stopped after the clear"), threadId: REPLACEMENT });
  await storage.cancelUnattempted(REF);
  fake.on("thread/read", () => sessionRead(REPLACEMENT, ["after"]));
  answer.resolve();
  await clearing;
  await clearSettled();
  await flushIndexedDBUntil(() => false);

  expect(await storage.getOutbox(closed.clientMutationId)).toBeUndefined();
  expect((await storage.getOutbox(kept.clientMutationId))?.state).toBe("canceled");
});

test.each([
  { disposition: "applied", current: true },
  { disposition: "replayed", current: false },
])("a clear answer ($disposition) is current mutation state: $current", async ({ disposition, current }) => {
  const fake = await openedSession();
  fake.on("thread/clear", (params) => clearAnswer(params, disposition));
  fake.on("thread/read", () => new Promise(() => {}));
  await threadsStore.getState().clearThread(REF);
  await clearSettled();
  const { mutationAuthorityRefs, mutationSnapshotRefs } = threadsStore.getState();
  expect([mutationAuthorityRefs.has(REF), mutationSnapshotRefs.has(REF)]).toEqual([current, current]);
});
