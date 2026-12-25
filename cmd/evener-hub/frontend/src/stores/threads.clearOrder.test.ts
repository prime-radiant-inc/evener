import "fake-indexeddb/auto";
import { RequestTimeoutError, type ThreadReadResponse } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { resetPendingTurnsStoreForTests } from "../panes/session/composer/queue/pendingTurnsStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { isUnansweredClear } from "./mutationOutbox";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import {
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  retryUnansweredClear,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { clearResponse, flushIndexedDBUntil, onTurnStart, readResponse } from "./threadsSessionActionsTestUtils";

const ref = "ref_a";
let restoreHydrationRetryScheduler: (() => void) | null = null;
let hydrationRetries: (() => void)[];
let storage: MutationOutboxIndexedDB;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  hydrationRetries = [];
  restoreHydrationRetryScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
    hydrationRetries.push(retry);
    return () => undefined;
  });
  await deleteMutationDatabase();
  let mintedId = 0;
  storage = new MutationOutboxIndexedDB({ createMutationId: () => `mutation-${++mintedId}` });
  setMutationStorageForTests(storage);
});

afterEach(() => {
  cleanup();
  restoreHydrationRetryScheduler?.();
  restoreHydrationRetryScheduler = null;
  resetThreadsStoreForTests();
});

function callsOf(fake: FakeClient, method: string): Record<string, unknown>[] {
  return fake.calls.filter((call) => call.method === method).map((call) => call.params as Record<string, unknown>);
}

test.each([
  { daemon: "gone", facts: { servedFrom: "saved-index" }, setAside: true },
  { daemon: "gone, by a hub that sends no serving facts", facts: {}, setAside: true },
  { daemon: "unread", facts: { servedFrom: "saved-index", fallbackReason: "live-read-failed" }, setAside: false },
])("a clear with no answer leaves the line once its session has stopped: $daemon", async ({ facts, setAside }) => {
  const fake = connectFakeClient("connecting");
  let snapshot: ThreadReadResponse = readResponse(ref);
  fake.on("thread/read", () => snapshot);
  fake.on("thread/clear", () => {
    throw new RequestTimeoutError("no answer");
  });
  onTurnStart(fake);
  fake.emitReady();
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().clearThread(ref);
  await flushIndexedDBUntil(() => callsOf(fake, "thread/clear").length > 0);

  snapshot = { ...readResponse(ref, { status: { type: "notLoaded" } }), ...facts };
  snapshot.thread.evener.mutationStateAuthoritative = false;
  await threadsStore.getState().refreshThread(ref);
  await threadsStore.getState().send(ref, "next");
  // A fixed pump: the refusing case must show that nothing goes out.
  await flushIndexedDBUntil(() => false, 60);
  expect((await storage.listRecovery(ref)).map(isUnansweredClear)).toEqual(setAside ? [true] : []);
  expect(callsOf(fake, "turn/start")).toHaveLength(setAside ? 1 : 0);
  expect(callsOf(fake, "thread/clear")).toHaveLength(1);
});

const turn = (id: string) => ({ id, status: "completed", itemsView: "" });
const shownTurns = () =>
  threadsStore
    .getState()
    .threads.get(ref)
    ?.turns.map(({ id }) => id);

// A Clear that ran although its answer was lost, set aside once its session had
// stopped. The daemon replays its receipt, which holds the empty replacement.
async function loseClearAnswer() {
  const fake = connectFakeClient("connecting");
  let read: () => ThreadReadResponse | Promise<ThreadReadResponse> = () =>
    readResponse(ref, { id: "thr_old", turns: [turn("before")] });
  fake.on("thread/read", () => read());
  fake.on("thread/clear", () => {
    throw new RequestTimeoutError("no answer");
  });
  onTurnStart(fake);
  fake.emitReady();
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().clearThread(ref);
  read = () => {
    const saved = readResponse(ref, { id: "thr_old", turns: [turn("before")], status: { type: "notLoaded" } });
    saved.thread.evener.mutationStateAuthoritative = false;
    return { ...saved, servedFrom: "saved-index" };
  };
  await threadsStore.getState().refreshThread(ref);
  await flushIndexedDBUntil(async () => (await storage.listRecovery(ref)).length === 1);
  const [lost] = await storage.listRecovery(ref);
  if (!lost) throw new Error("the lost Clear left no row");
  let onReplay = () => {};
  fake.on("thread/clear", (params) => {
    onReplay();
    const receipt = clearResponse(params, readResponse(ref, { id: "thr_new", turns: [] }).thread);
    return { ...receipt, receipt: { ...receipt.receipt, disposition: "replayed" } };
  });
  return {
    fake,
    retry: () => retryUnansweredClear(lost.clientMutationId, ref),
    serve: (next: typeof read) => {
      read = next;
    },
    serveOnceReplayed: (next: typeof read) => {
      onReplay = () => {
        read = next;
      };
    },
  };
}

const replacement = () => ({
  ...readResponse(ref, { id: "thr_new", turns: [turn("since")] }),
  snapshot: { incarnation: "inc-2", length: 1 },
});
const settled = async () => (await storage.listOutbox(ref)).length + (await storage.listRecovery(ref)).length === 0;

test("the replayed receipt of a lost Clear hides nothing that was sent since", async () => {
  const { fake, retry, serve } = await loseClearAnswer();
  serve(replacement);
  await threadsStore.getState().refreshThread(ref);
  expect(shownTurns()).toEqual(["since"]);
  const seen = new Set<string>();
  const stop = threadsStore.subscribe(() => seen.add(JSON.stringify(shownTurns())));

  await retry();
  await flushIndexedDBUntil(settled);
  await flushIndexedDBUntil(() => false, 10);
  stop();
  expect(await settled()).toBe(true);
  expect([...seen]).toEqual([JSON.stringify(["since"])]);
  const order = fake.calls.map((call) => call.method);
  expect(order.lastIndexOf("thread/read")).toBeGreaterThan(order.lastIndexOf("thread/clear"));
});

test("a replayed Clear keeps the messages that a Stop held in the replacement", async () => {
  const { retry, serve } = await loseClearAnswer();
  serve(replacement);
  await threadsStore.getState().refreshThread(ref);
  const held = async (instanceId: string) => {
    const { clientMutationId } = await storage.enqueueIntent({
      targetRef: ref,
      threadId: instanceId,
      instanceId,
      method: "turn/queue",
      payload: { ref, input: [] },
      attachments: [],
      optimisticDisplay: null,
    });
    return clientMutationId;
  };
  await held("thr_old");
  const kept = await held("thr_new");
  await storage.cancelUnattempted(ref);

  await retry();
  await flushIndexedDBUntil(async () => (await storage.listOutbox(ref)).length === 1);
  await flushIndexedDBUntil(() => false, 10);
  expect((await storage.listOutbox(ref)).map((row) => row.clientMutationId)).toEqual([kept]);
});

test.each(["the read", "the connection"])(
  "a replayed Clear settles, empties the old conversation and shows the new one after %s fails",
  async (failure) => {
    const { fake, retry, serve, serveOnceReplayed } = await loseClearAnswer();
    await threadsStore.getState().watchThread(ref, { includeTurns: true });
    const watchedTurns = () =>
      threadsStore
        .getState()
        .watchedThreads.get(ref)
        ?.turns.map(({ id }) => id);
    expect(watchedTurns()).toEqual(["before"]);
    const answer = deferred<ThreadReadResponse>();
    serveOnceReplayed(() => answer.promise);
    expect(shownTurns()).toEqual(["before"]);
    await retry();
    await flushIndexedDBUntil(settled);
    expect(await settled()).toBe(true);
    expect(shownTurns()).toEqual([]);

    if (failure === "the connection") fake.emitStateChange("reconnecting");
    answer.reject(new RequestTimeoutError("no answer"));
    await flushIndexedDBUntil(() => false, 10);
    expect(shownTurns()).toEqual([]);
    expect(watchedTurns()).toEqual([]);
    serve(replacement);
    if (failure === "the connection") fake.emitReady();
    else for (const again of hydrationRetries) again();
    await flushIndexedDBUntil(() => shownTurns()?.length === 1);
    // A fixed pump: the read's reconciliation may not outlive the case.
    await flushIndexedDBUntil(() => false, 30);
    expect(shownTurns()).toEqual(["since"]);
    expect(watchedTurns()).toEqual(["since"]);
  },
);
