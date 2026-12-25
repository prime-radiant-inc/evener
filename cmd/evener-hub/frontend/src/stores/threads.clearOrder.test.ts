import "fake-indexeddb/auto";
import { RequestTimeoutError, type ThreadReadResponse } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { resetPendingTurnsStoreForTests } from "../panes/session/composer/queue/pendingTurnsStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES, testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { isUnansweredClear } from "./mutationOutbox";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import {
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { clearResponse, flushIndexedDBUntil, onTurnStart, readResponse } from "./threadsSessionActionsTestUtils";

const ref = "ref_a";
let restoreHydrationRetryScheduler: (() => void) | null = null;
let storage: MutationOutboxIndexedDB;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  restoreHydrationRetryScheduler = installHydrationRetrySchedulerForTests(() => () => undefined);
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

const replacement = testThread(ref, {
  id: "thr_new",
  evener: { ref, instanceId: "instance_new", capabilities: ALL_CAPABILITIES, queue: { revision: 0 } },
});

test("a message written while a clear is under way goes to the new conversation", async () => {
  const fake = connectFakeClient("connecting");
  fake.on("thread/read", () => readResponse(ref));
  const answer = deferred<void>();
  fake.on("thread/clear", async (params) => {
    await answer.promise;
    return clearResponse(params, replacement);
  });
  onTurnStart(fake);
  fake.emitReady();
  await threadsStore.getState().ensureThread(ref);
  const clearing = threadsStore.getState().clearThread(ref);
  await flushIndexedDBUntil(() => callsOf(fake, "thread/clear").length > 0);
  await threadsStore.getState().send(ref, "next");
  expect(callsOf(fake, "turn/start")).toHaveLength(0);
  answer.resolve();
  await clearing;
  await flushIndexedDBUntil(() => callsOf(fake, "turn/start").length > 0);
  expect(callsOf(fake, "turn/start").map((params) => params.expectedInstanceId)).toEqual(["instance_new"]);
});

test("a clear whose outcome was unknown still goes out before the message written after it", async () => {
  const fake = connectFakeClient("connecting");
  let status = "idle";
  fake.on("thread/read", () => readResponse(ref, { status: { type: status } }));
  fake.on("thread/clear", () => {
    throw new RequestTimeoutError("no answer");
  });
  onTurnStart(fake);
  fake.emitReady();
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().clearThread(ref);
  status = "restartRequired";
  await threadsStore.getState().refreshThread(ref);
  await flushIndexedDBUntil(async () => (await storage.getOutbox("mutation-1"))?.state === "blockedUnknown");
  status = "idle";
  const [clear] = await storage.listOutbox(ref);
  await storage.enqueueIntent({ ...messageIntent(clear?.threadId), createdAt: Date.now() });
  fake.on("thread/clear", (params) => clearResponse(params, replacement));
  await threadsStore.getState().refreshThread(ref);
  await flushIndexedDBUntil(() => callsOf(fake, "turn/start").length > 0);
  const order = fake.calls.map((call) => call.method).filter((method) => /^(thread\/clear|turn\/start)$/.test(method));
  expect(order).toEqual(["thread/clear", "thread/clear", "turn/start"]);
  expect(new Set(callsOf(fake, "thread/clear").map((params) => params.clientMutationId)).size).toBe(1);
  expect(callsOf(fake, "turn/start")[0]?.expectedInstanceId).toBe("instance_new");
});

function messageIntent(instance = "thr_ref_a") {
  return {
    targetRef: ref,
    threadId: instance,
    method: "turn/start",
    payload: { ref, expectedInstanceId: instance, input: [{ type: "text", text: "message" }] } as Record<
      string,
      unknown
    >,
    attachments: [],
    optimisticDisplay: null,
  };
}

test("only a message written after the clear moves to the conversation that replaced it", async () => {
  await storage.enqueueIntent({ ...messageIntent(), createdAt: 10 });
  const clear = await storage.enqueueIntent({
    ...messageIntent(),
    createdAt: 20,
    method: "thread/clear",
    payload: { ref, expectedInstanceId: "thr_ref_a" },
  });
  // Pressed before the Clear, and written to storage after it.
  await storage.enqueueIntent({ ...messageIntent(), createdAt: 15 });
  const attempted = await storage.enqueueIntent({ ...messageIntent(), createdAt: 30 });
  await storage.markAttempted(attempted.clientMutationId);
  const moved = await storage.enqueueIntent({ ...messageIntent(), createdAt: 30 });

  await storage.moveMessagesBehindClear(clear.clientMutationId, { threadId: "thr_ref_a" });
  expect((await storage.listOutbox(ref)).every((row) => row.payload.expectedInstanceId === "thr_ref_a")).toBe(true);

  await storage.moveMessagesBehindClear(clear.clientMutationId, { threadId: "thr_new", instanceId: "instance_new" });
  const rows = await storage.listOutbox(ref);
  expect(
    rows.filter((row) => row.payload.expectedInstanceId === "instance_new").map((row) => row.clientMutationId),
  ).toEqual([moved.clientMutationId]);
});

// A resend under an inherited id may repeat a message that the old conversation
// already took.
test("a message resent under the id of an earlier attempt stays with the old conversation", async () => {
  const lost = await storage.enqueueIntent({ ...messageIntent(), createdAt: 10 });
  await storage.markAttempted(lost.clientMutationId);
  await storage.transferToRecovery(lost.clientMutationId, "rejected", undefined, { wireDeliveryUncertain: true });
  const clear = await storage.enqueueIntent({
    ...messageIntent(),
    createdAt: 20,
    method: "thread/clear",
    payload: { ref, expectedInstanceId: "thr_ref_a" },
  });
  const resent = await storage.resendRecovery(lost.clientMutationId, messageIntent());
  await storage.moveMessagesBehindClear(clear.clientMutationId, { threadId: "thr_new", instanceId: "instance_new" });
  expect((await storage.getOutbox(resent?.clientMutationId ?? ""))?.payload).toMatchObject({
    clientMutationId: lost.clientMutationId,
    expectedInstanceId: "thr_ref_a",
  });
});
