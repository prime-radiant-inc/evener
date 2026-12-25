import "fake-indexeddb/auto";
import { RequestTimeoutError, type ThreadReadResponse } from "@evener/appwire-client";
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
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { flushIndexedDBUntil, onTurnStart, readResponse } from "./threadsSessionActionsTestUtils";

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
