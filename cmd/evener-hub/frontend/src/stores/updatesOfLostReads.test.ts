import "fake-indexeddb/auto";
import type { ThreadItem, ThreadModel, ThreadReadParams, ThreadReadResponse } from "@evener/appwire-client";
import { type FakeClient, gateSettlements, type Settlement } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { emitHistoryUpdated, testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import {
  flushLiveWrite,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  clearCachedSessions,
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  threadsStore,
} from "./threads";
import { flushUntil } from "./threadsSessionActionsTestUtils";
import { MemoryTranscriptCachePort } from "./transcriptCachePort";

// A hub with outline history answers a read that names what the page holds with
// the changes after that length alone. An update the page passes over without
// showing it, or a gap it passes over without asking, is never named again.
const REF = "local:lost-reads";
const THREAD = `thr_${REF}`;
const INCARNATION = "inc-1";
const OPENED_AT = 40;

const message = (entry: number, version = 1, text = `message ${entry}`): ThreadItem => ({
  type: "agentMessage",
  id: `item_${entry}`,
  transcriptKey: `key_${entry}`,
  turnId: "turn_1",
  position: { entry, item: 0 },
  text,
  version,
});
const tool = (status: string, version: number): ThreadItem => ({
  type: "commandExecution",
  id: "item_1",
  transcriptKey: "key_1",
  turnId: "turn_1",
  position: { entry: 1, item: 0 },
  toolName: "shell",
  status,
  version,
});

// Outlives the page, like the browser's storage.
class BrowserStorage extends MemoryTranscriptCachePort {
  override close(): void {}
}

let port: BrowserStorage;
let client: FakeClient;
let reads: Settlement[];
let retries: (() => void)[];
let restoreScheduler: () => void;
let recorded: { length: number; items: ThreadItem[] }[];

function record(length: number, ...items: ThreadItem[]): void {
  recorded.push({ length, items });
}

function announce(length: number, ...items: ThreadItem[]): void {
  record(length, ...items);
  emitHistoryUpdated(client, REF, THREAD, { snapshot: { incarnation: INCARNATION, length }, items });
}

const requests = (): ThreadReadParams[] =>
  client.calls.filter((call) => call.method === "thread/read").map((call) => call.params as ThreadReadParams);

function answer(index: number): void {
  const request = requests()[index];
  const held = request?.heldSnapshot?.length;
  const changed = new Map<string, ThreadItem>();
  for (const { length, items } of recorded) {
    if (held !== undefined && length <= held) continue;
    for (const item of items) changed.set(item.id, item);
  }
  const items = [...changed.values()].sort((a, b) => (a.position?.entry ?? 0) - (b.position?.entry ?? 0));
  const turns = [{ id: "turn_1", status: "inProgress", itemsView: "full", version: 1, items }];
  const response = {
    thread: testThread(REF, { turns: held === undefined ? turns : [] }),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: INCARNATION, length: recorded.at(-1)?.length ?? 0 },
    requestGeneration: request?.requestGeneration,
    ...(held === undefined ? {} : { deltaOnly: true, changes: { items } }),
  } as ThreadReadResponse;
  reads[index]?.resolve(response);
}

function connect(): void {
  client = connectReadyFakeClient((fake) => {
    fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
    fake.on("thread/unsubscribe", () => ({}));
  });
  reads = gateSettlements(client, "thread/read");
}

const issued = async (count: number): Promise<void> => {
  await flushUntil(() => reads.length >= count);
  expect(reads).toHaveLength(count);
};
const reread = (): void =>
  void threadsStore
    .getState()
    .refreshThread(REF)
    .catch(() => {});
const rowsOf = (model: ThreadModel | undefined) =>
  (model?.turns ?? []).flatMap((turn) => turn.items.map((item) => [item.id, item.status ?? ""]));
const rows = () => rowsOf(threadsStore.getState().threads.get(REF));
const entries = (from: number, to: number) =>
  Array.from({ length: to - from + 1 }, (_, index) => [`item_${from + index}`, ""]);

async function retry(): Promise<void> {
  await flushUntil(() => retries.length > 0);
  expect(retries).toHaveLength(1);
  retries.shift()?.();
}

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  port = new BrowserStorage();
  setTranscriptCachePortForTests(port);
  retries = [];
  restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, run) => {
    retries.push(run);
    return () => {};
  });
  recorded = [];
  record(OPENED_AT, tool("inProgress", 1), message(2));
  connect();
});

afterEach(() => {
  restoreScheduler();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

async function open(): Promise<void> {
  const opened = threadsStore.getState().ensureThread(REF);
  await issued(1);
  answer(0);
  await opened;
  await settleOutlineWritesForTests();
  expect(rows()).toEqual([["item_1", "inProgress"], ...entries(2, 2)]);
}

const failSecondRead = async (): Promise<void> => {
  reads[1]?.reject(new Error("the connection broke"));
  await flushUntil(() => retries.length > 0);
};

describe("a read of the conversation in front that fails", () => {
  beforeEach(open);

  it("leaves what it held back to the page, and the next answer shows nothing twice", async () => {
    reread();
    await issued(2);
    announce(41, tool("completed", 2), message(3));
    await failSecondRead();
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 3)]);
    announce(42, message(4));

    await retry();
    await issued(3);
    expect(requests()[2]?.heldSnapshot?.length).toBe(OPENED_AT);
    answer(2);
    await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 1);
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);

    // The answer closed the question: the next read continues from its cut.
    reread();
    await issued(4);
    expect(requests()[3]?.heldSnapshot?.length).toBe(42);
  });

  it("leaves the rows it was sent for to the next read", async () => {
    record(41, tool("completed", 2), message(3));
    client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD } });
    await issued(2);
    announce(42, message(4));
    await failSecondRead();
    expect(rows()).toEqual([["item_1", "inProgress"], ...entries(2, 2), ...entries(4, 4)]);
    announce(43, message(5));

    await retry();
    await issued(3);
    answer(2);
    await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 1);
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 5)]);
  });

  it("leaves them to the read after a saved-history answer too", async () => {
    record(41, tool("completed", 2), message(3));
    client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD } });
    await issued(2);
    announce(42, message(4));
    await failSecondRead();
    announce(43, message(5));
    await retry();
    await issued(3);
    reads[2]?.resolve({
      thread: testThread(REF, {
        turns: [{ id: "turn_1", status: "inProgress", itemsView: "full", version: 1, items: [message(2)] }],
      }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: INCARNATION, length: OPENED_AT },
      requestGeneration: requests()[2]?.requestGeneration,
      servedFrom: "saved-index",
      fallbackReason: "live-read-failed",
    });
    await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 1);
    reread();
    await issued(4);
    answer(3);
    await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 2);
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 5)]);
  });

  it("leaves a saved copy whose next opening shows every row once", async () => {
    record(41, tool("completed", 2), message(3));
    client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD } });
    await issued(2);
    announce(42, message(4));
    await failSecondRead();
    announce(43, message(5));
    const session = outlineSessionForTests(REF);
    if (session === undefined) throw new Error("the conversation has no saved copy");
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();

    resetThreadsStoreForTests();
    resetConnectionStoreForTests();
    setTranscriptCachePortForTests(port);
    connect();
    const reopened = threadsStore.getState().ensureThread(REF);
    await issued(1);
    expect(requests()[0]?.heldSnapshot).toEqual({ incarnation: INCARNATION, length: OPENED_AT });
    expect(rows()).toEqual([["item_1", "inProgress"], ...entries(2, 2), ...entries(4, 5)]);
    answer(0);
    await reopened;
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 5)]);
  });
});

it("a read replaced by one that fails leaves what both held back", async () => {
  await open();
  reread();
  await issued(2);
  announce(41, tool("completed", 2), message(3));
  reread();
  await issued(3);
  announce(42, message(4));
  reads[2]?.reject(new Error("the connection broke"));
  await flushUntil(() => retries.length > 0);
  expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);
});

it("a read that cannot hold the next update leaves what it held back", async () => {
  // A background holder alone bounds what a pending read may hold.
  const background = acquireBackgroundThread(REF);
  try {
    await issued(1);
    answer(0);
    await background.ready;
    client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD } });
    await issued(2);
    announce(41, tool("completed", 2), message(3));
    announce(42, message(4, 1, "x".repeat(5 * 1024 * 1024)));
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);

    reads[1]?.reject(new Error("the connection broke"));
    await retry();
    await issued(3);
    expect(requests()[2]?.heldSnapshot?.length).toBe(OPENED_AT);
    answer(2);
    await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 1);
    expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);
  } finally {
    await background.release();
  }
});

it("a failed read of a watched conversation leaves what it held back", async () => {
  const watched = threadsStore.getState().watchThread(REF, { includeTurns: true });
  await issued(1);
  answer(0);
  await watched;
  client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD } });
  await issued(2);
  announce(41, tool("completed", 2), message(3));
  await failSecondRead();
  announce(42, message(4));
  expect(rowsOf(threadsStore.getState().watchedThreads.get(REF))).toEqual([["item_1", "completed"], ...entries(2, 4)]);
  await retry();
  await issued(3);
  expect(requests()[2]?.heldSnapshot?.length).toBe(OPENED_AT);
});

it("a failed first read over a saved copy leaves the next one the saved copy's place", async () => {
  await open();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
  setTranscriptCachePortForTests(port);
  connect();
  record(41, tool("completed", 2), message(3));
  void threadsStore
    .getState()
    .ensureThread(REF)
    .catch(() => {});
  await issued(1);
  announce(42, message(4));
  reads[0]?.reject(new Error("the connection broke"));
  await flushUntil(() => retries.length > 0);
  announce(43, message(5));
  const session = outlineSessionForTests(REF);
  if (session) await flushLiveWrite(session);
  await settleOutlineWritesForTests();
  await retry();
  await issued(2);
  expect(requests()[1]?.heldSnapshot?.length).toBe(OPENED_AT);
  answer(1);
  await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 0);
  expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 5)]);
});

it("a read that a cleared cache ends leaves what it held back", async () => {
  await open();
  reread();
  await issued(2);
  announce(41, tool("completed", 2), message(3));
  const cleared = clearCachedSessions();
  announce(42, message(4));
  await cleared;
  expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);
  await issued(3);
  answer(2);
  await flushUntil(() => (threadsStore.getState().hydrations.get(REF) ?? 0) > 1);
  expect(rows()).toEqual([["item_1", "completed"], ...entries(2, 4)]);
});
