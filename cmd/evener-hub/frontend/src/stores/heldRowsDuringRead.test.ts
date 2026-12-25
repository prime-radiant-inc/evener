import "fake-indexeddb/auto";
import type { ThreadItem, ThreadReadResponse } from "@evener/appwire-client";
import { type FakeClient, gateSettlements, type Settlement } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, expect, it } from "vitest";
import { emitHistoryUpdated, testThread } from "../threadTestUtils";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  threadsStore,
} from "./threads";
import { connectMutationClient, flushUntil } from "./threadsSessionActionsTestUtils";

// A daemon without outline history answers a read with its latest rows and
// names no change to an older row.
const REF = "ref_a";
const THREAD = `thr_${REF}`;
const TURN = "turn_1";
const ROWS = 39;
const WINDOW = 26;

const row = (index: number, status: string, version: number): ThreadItem => ({
  type: "commandExecution",
  id: `item_${index}`,
  transcriptKey: `key_${index}`,
  turnId: TURN,
  position: { entry: 24, item: index },
  toolName: "shell",
  status,
  version,
});
const rows = (status: string, version: number, from = 0) =>
  Array.from({ length: ROWS - from }, (_, index) => row(from + index, status, version));
const turn = (items: ThreadItem[]) => ({ id: TURN, status: "inProgress", itemsView: "full", version: 24, items });

let client: FakeClient;
let reads: Settlement[];
let retries: (() => void)[];
let restoreScheduler: () => void;

function answer(index: number, items: ThreadItem[], length: number, incarnation = "inc-1"): void {
  const requests = client.calls.filter((call) => call.method === "thread/read");
  const response: ThreadReadResponse = {
    thread: testThread(REF, { turns: [turn(items)] }),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation, length },
    requestGeneration: (requests[index]?.params as { requestGeneration?: number } | undefined)?.requestGeneration,
  };
  reads[index]?.resolve(response);
}

const issued = (count: number) => flushUntil(() => reads.length >= count);
const reread = () =>
  void threadsStore
    .getState()
    .refreshThread(REF)
    .catch(() => {});
const statuses = () =>
  (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((held) => held.items.map((item) => item.status));
const hydrations = () => threadsStore.getState().hydrations.get(REF) ?? 0;

beforeEach(async () => {
  resetThreadsStoreForTests();
  retries = [];
  restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
    retries.push(retry);
    return () => {};
  });
  client = connectMutationClient();
  reads = gateSettlements(client, "thread/read");
  const opened = threadsStore.getState().ensureThread(REF);
  await issued(1);
  answer(0, rows("inProgress", 24), 100);
  await opened;
  expect(statuses()).toEqual(Array(ROWS).fill("inProgress"));
});

afterEach(() => {
  restoreScheduler();
  resetThreadsStoreForTests();
});

const complete = () =>
  emitHistoryUpdated(client, REF, THREAD, {
    snapshot: { incarnation: "inc-1", length: 200 },
    items: rows("completed", 25),
  });

it("keeps a change to a row that the answer of a pending read does not name", async () => {
  reread();
  await issued(2);
  complete();
  const before = hydrations();
  answer(1, rows("completed", 25, ROWS - WINDOW), 300);
  await flushUntil(() => hydrations() > before);
  expect(statuses()).toEqual(Array(ROWS).fill("completed"));
});

it("hands such a change on to the read that replaces a pending one", async () => {
  reread();
  await issued(2);
  complete();
  reread();
  await issued(3);
  const before = hydrations();
  answer(2, rows("completed", 25, ROWS - WINDOW), 300);
  await flushUntil(() => hydrations() > before);
  expect(statuses()).toEqual(Array(ROWS).fill("completed"));
});

it("keeps such a change when the pending read fails and is tried again", async () => {
  reread();
  await issued(2);
  complete();
  reads[1]?.reject(new Error("the connection broke"));
  await flushUntil(() => retries.length > 0);
  retries.shift()?.();
  await issued(3);
  const before = hydrations();
  answer(2, rows("completed", 25, ROWS - WINDOW), 300);
  await flushUntil(() => hydrations() > before);
  expect(statuses()).toEqual(Array(ROWS).fill("completed"));
});

it("keeps such a change when a frame too large to hold ends the pending read", async () => {
  // A background owner bounds what a pending read may hold.
  const background = acquireBackgroundThread(REF);
  try {
    await background.ready;
    reread();
    await issued(2);
    complete();
    emitHistoryUpdated(client, REF, THREAD, {
      snapshot: { incarnation: "inc-1", length: 201 },
      items: [{ ...row(ROWS - 1, "completed", 26), output: "x".repeat(5 * 1024 * 1024) }],
    });
    expect(retries).toHaveLength(1);
    expect(statuses()).toEqual(Array(ROWS).fill("completed"));
  } finally {
    await background.release();
  }
});

it("never takes a row back to an older state", async () => {
  emitHistoryUpdated(client, REF, THREAD, {
    snapshot: { incarnation: "inc-1", length: 200 },
    items: rows("completed", 25),
  });
  reread();
  await issued(2);
  emitHistoryUpdated(client, REF, THREAD, {
    snapshot: { incarnation: "inc-1", length: 150 },
    items: rows("inProgress", 24),
  });
  const before = hydrations();
  answer(1, rows("completed", 25, ROWS - WINDOW), 300);
  await flushUntil(() => hydrations() > before);
  expect(statuses()).toEqual(Array(ROWS).fill("completed"));
});

it("drops the change when the answer is of another history", async () => {
  reread();
  await issued(2);
  complete();
  const before = hydrations();
  answer(1, [row(0, "inProgress", 3)], 50, "inc-2");
  await flushUntil(() => hydrations() > before);
  expect(statuses()).toEqual(["inProgress"]);
});
