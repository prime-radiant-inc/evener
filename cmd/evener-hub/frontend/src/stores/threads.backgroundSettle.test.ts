import "fake-indexeddb/auto";
import type { AnyNotification } from "@evener/appwire-client";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { holdNextWriteTransaction, nextRealTask } from "./testing/stalledIndexedDB";
import { acquireBackgroundThread, resetThreadsStoreForTests, settleBackgroundTranscriptsForTests } from "./threads";

// Mechanism probe for settleBackgroundTranscriptsForTests: it must drain the
// v5 outline write a live frame issues. This probe holds that write's real
// IndexedDB transaction open and asserts the helper does not resolve until it
// is released: a no-op helper resolves here immediately and fails the first
// assertion.
const REF = "local:settle-probe";
// The v5 outline cache's readwrite transaction. Holding exactly this scope
// stalls one real outline write.
const WRITE_STORES = [
  "cacheState",
  "refGenerations",
  "sessionMeta",
  "sessionRefs",
  "outlineItems",
  "turns",
  "itemBodies",
];

let cache: IndexedDBTranscriptCachePort;

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `background-settle-probe-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});

afterEach(() => {
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
  cache.close();
});

function connectClient(): FakeClient {
  const fake = new FakeClient("ready");
  fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
  fake.on("thread/read", (params) => ({
    ...currentRead(params.ref ?? REF),
    requestGeneration: params.requestGeneration,
  }));
  fake.on("thread/unsubscribe", () => ({}));
  connectionStore.getState().connect(fake);
  return fake;
}

function completedFrame(ref: string, position: number): AnyNotification {
  return {
    method: "history/updated",
    params: {
      ref,
      threadId: `thr_${ref}`,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: position },
      turns: [{ id: `turn_${position}`, status: "completed", itemsView: "full", version: 1, items: [] }],
      items: [
        {
          type: "agentMessage",
          id: `item_${position}`,
          turnId: `turn_${position}`,
          transcriptKey: `apptranscript-item-v2:turn_${position}:0:0`,
          position: { entry: position, item: 0 },
          version: 1,
          text: `${position}:`.padEnd(1024, "x"),
          status: "completed",
        },
      ],
    },
  } satisfies AnyNotification;
}

test("settleBackgroundTranscriptsForTests waits for a real in-flight outline write", async () => {
  const fake = connectClient();
  const background = acquireBackgroundThread(REF);
  let hold: ReturnType<typeof holdNextWriteTransaction> | undefined;
  try {
    await background.ready;
    // The first outline write is issued a task after the read publishes; drain
    // it so the next write we hold is the one this notification issues.
    await new Promise((resolve) => setTimeout(resolve, 50));
    await settleOutlineWritesForTests();
    expect(outlineSessionForTests(REF)?.cacheWritten).toBe(true);
    await settleOutlineWritesForTests();

    hold = holdNextWriteTransaction(WRITE_STORES);
    fake.emitNotification(completedFrame(REF, 1));
    await new Promise((r) => setTimeout(r, 400));
    // The accept path issues the background batch synchronously; wait until the
    // held transaction has been opened and its completion event delivered (the
    // work is durably done yet still in flight for everything awaiting it).
    await hold.reached;

    const settle = settleBackgroundTranscriptsForTests();
    let settled = false;
    void settle.then(
      () => {
        settled = true;
      },
      () => {
        settled = true;
      },
    );
    // Two real macrotask hops: enough for a no-op helper to have resolved.
    await nextRealTask();
    await nextRealTask();
    expect(settled).toBe(false);

    hold.release();
    await settle;
    expect(settled).toBe(true);
  } finally {
    hold?.release();
    await background.release();
  }
});
