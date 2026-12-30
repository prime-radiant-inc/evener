// The bounded real resync buffer: completed recorded input a held
// background hydration cannot publish yet is charged to the store's pending
// buffer, capped at 4 MiB, and released when the response's cut runs. The
// durable storage assertions that used the retired v4 entry repository live in
// threads.outlineCache.test.ts / threads.sessionCache.test.ts now.
import type { AnyNotification, ThreadReadResponse } from "@evener/appwire-client";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  backgroundTranscriptSnapshotForTests,
  pendingThreadHydrationUpdatesForTests,
  resetThreadsStoreForTests,
  settleBackgroundTranscriptsForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";
import { MemoryTranscriptCachePort } from "./transcriptCachePort";

const LIMIT = 4 * 1024 * 1024;

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
});
afterEach(() => {
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

function connectClient(): FakeClient {
  const fake = connectReadyFakeClient((client) => {
    client.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
    client.on("thread/read", (params) => {
      const { requestGeneration: _generation, ...response } = currentRead(params.ref ?? "local:buffer-budget");
      return { ...response };
    });
    client.on("thread/unsubscribe", () => ({}));
  });
  return fake;
}

function completedFrame(ref: string, position: number) {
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
          text: `${position}:`.padEnd(1024 * 1024, "x"),
          status: "completed",
        },
      ],
    },
  } satisfies AnyNotification;
}

function actualBufferedBytes(): number {
  return pendingThreadHydrationUpdatesForTests().reduce(
    (sum, update) => sum + new TextEncoder().encode(JSON.stringify(update.notification)).byteLength,
    0,
  );
}

test.each([false, true])("completed recorded input has a bounded real resync buffer, pending=%s", async (pending) => {
  const ref = "local:buffer-budget";
  const fake = connectClient();
  const background = acquireBackgroundThread(ref);
  const source = deferred<ThreadReadResponse>();
  const frames = Array.from({ length: 5 }, (_, index) => completedFrame(ref, 41 + index));
  const observations: Array<{ bytes: number; charged: number; count: number }> = [];
  try {
    await background.ready;
    await settleEntryTranscriptForTests(ref);
    if (pending) {
      fake.on("thread/read", () =>
        source.promise.then(({ requestGeneration: _generation, ...result }) => ({ ...result })),
      );
      fake.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: `thr_${ref}` } });
      await expect.poll(() => fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(2);
    }
    for (const frame of frames) {
      fake.emitNotification(frame);
      // The resync read is deliberately still on the wire: draining outline
      // writes must not await an issued network hydration.
      await settleBackgroundTranscriptsForTests();
      observations.push({
        bytes: actualBufferedBytes(),
        charged: backgroundTranscriptSnapshotForTests().pendingBytes,
        count: pendingThreadHydrationUpdatesForTests().length,
      });
    }
    const bytes = actualBufferedBytes();
    expect(bytes).toBeLessThanOrEqual(LIMIT);
    expect(backgroundTranscriptSnapshotForTests().pendingBytes).toBe(bytes);
    for (const observation of observations) {
      expect(observation.bytes).toBeLessThanOrEqual(LIMIT);
      expect(observation.charged).toBe(observation.bytes);
    }
    expect(observations.map((observation) => observation.count)).toEqual(pending ? [1, 2, 3, 0, 0] : [0, 0, 0, 0, 0]);
    if (pending) {
      source.resolve(currentRead(ref) as ThreadReadResponse);
      await expect.poll(() => backgroundTranscriptSnapshotForTests().networkHydrations).toBe(0);
      await settleEntryTranscriptForTests(ref);
      expect(backgroundTranscriptSnapshotForTests().pendingBytes).toBe(0);
      expect(threadsStore.getState().threads.has(ref)).toBe(true);
    }
  } finally {
    source.resolve(currentRead(ref) as ThreadReadResponse);
    await background.release();
  }
});
