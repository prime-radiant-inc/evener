import { testThread } from "../threadTestUtils";
import "fake-indexeddb/auto";
import { hydrateThread, type ThreadReadResponse } from "@evener/appwire-client";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import { putThreadModel, resetThreadsStoreForTests, threadsStore } from "./threads";

let cache: IndexedDBTranscriptCachePort;
beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `foreground-release-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});
afterEach(() => {
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});
const connectFakeClient = () => connectReadyFakeClient((fake) => fake.on("thread/unsubscribe", () => ({})));

function readResponse(ref: string, requestGeneration?: number): ThreadReadResponse {
  return {
    thread: testThread(ref),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
    requestGeneration: requestGeneration ?? 1,
  };
}

describe("useThreadsStore.releaseThread", () => {
  test("refcounts panes; stops tracking only when the last pane releases", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a"); // pane 1
    await threadsStore.getState().ensureThread("ref_a"); // pane 2 (refcount 2, no re-read)

    threadsStore.getState().releaseThread("ref_a"); // pane 1 leaves
    expect(threadsStore.getState().threads.has("ref_a")).toBe(true); // pane 2 still open

    threadsStore.getState().releaseThread("ref_a"); // pane 2 leaves
    // v5: the last release retires the owner and drops the model synchronously.
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
  });

  test("session and panel lifecycle claims survive close and remount reordering until the final reference releases", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", params.requestGeneration));

    await threadsStore.getState().ensureThread("ref_a"); // session pane mounts
    await threadsStore.getState().ensureThread("ref_a"); // panel pane mounts
    threadsStore.getState().releaseThread("ref_a"); // session pane closes first
    expect(threadsStore.getState().threads.has("ref_a")).toBe(true);

    // A dockview reorder can remount the session before it unmounts the panel.
    // The hand-off must remain refcounted instead of transiently evicting the
    // hydrated model or issuing another read.
    await threadsStore.getState().ensureThread("ref_a");
    threadsStore.getState().releaseThread("ref_a"); // panel pane unmounts
    expect(threadsStore.getState().threads.has("ref_a")).toBe(true);
    expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);

    threadsStore.getState().releaseThread("ref_a"); // remounted session is the last reference
    // v5: the last release retires the owner and drops the model synchronously.
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
  });

  test("releasing an untracked ref is a harmless no-op", () => {
    expect(() => threadsStore.getState().releaseThread("never_tracked")).not.toThrow();
  });

  test("the final pane release unsubscribes the ref on the wire; earlier releases do not", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a"); // pane 1
    await threadsStore.getState().ensureThread("ref_a"); // pane 2

    threadsStore.getState().releaseThread("ref_a"); // pane 1 leaves
    expect(fake.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(0);

    threadsStore.getState().releaseThread("ref_a"); // last pane leaves
    const unsubscribes = fake.calls.filter((call) => call.method === "thread/unsubscribe");
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
    expect(unsubscribes).toHaveLength(1);
    expect(unsubscribes[0]?.params).toMatchObject({ ref: "ref_a" });
  });

  test("a released-then-re-ensured ref re-subscribes with subscribe:true again", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");
    threadsStore.getState().releaseThread("ref_a");
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
    expect(fake.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(1);

    await threadsStore.getState().ensureThread("ref_a");
    expect(threadsStore.getState().threads.has("ref_a")).toBe(true);
    const reads = fake.calls.filter((call) => call.method === "thread/read");
    expect(reads.length).toBeGreaterThanOrEqual(2);
    expect(reads[0]?.params).toMatchObject({ subscribe: true });
    // A re-claimed ref joins a fresh subscription for its new membership.
    expect(reads[1]?.params).toMatchObject({ subscribe: true });
    // The second final release ends the new membership on the wire.
    threadsStore.getState().releaseThread("ref_a");
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
    expect(fake.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(2);
  });
});

describe("putThreadModel ref invariant (map key === model.ref)", () => {
  // Round-2 fix, second finding: the replace path already threw when a
  // model's ref disagreed with the slot it was filed under; the pure-add
  // path now throws for the same disagreement. Both guards exist for the
  // routing index (see the routing-index describe block above): a model
  // filed under a key its own ref contradicts would mis-route every
  // ref-routed frame for that key, so it fails loudly at the membership
  // boundary instead.
  test("adding a model whose ref disagrees with the map key throws", () => {
    const model = hydrateThread(readResponse("ref_other"), "ref_other", Date.now());
    expect(() => putThreadModel("ref_a", model)).toThrow(/map key and model\.ref must agree/);
    // Nothing was filed: the store keeps whatever it had at that key.
    expect(threadsStore.getState().threads.has("ref_a")).toBe(false);
  });

  test("replacing a model whose ref disagrees with the map key still throws (pre-existing guard)", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");

    const moved = hydrateThread(readResponse("ref_moved"), "ref_moved", Date.now());
    expect(() => putThreadModel("ref_a", moved)).toThrow(/map key and model\.ref must agree/);
    // The tracked model is untouched by the rejected put.
    expect(threadsStore.getState().threads.get("ref_a")?.ref).toBe("ref_a");
  });

  test("an agreeing add still lands (guard does not reject the legitimate path)", () => {
    const model = hydrateThread(readResponse("ref_a"), "ref_a", Date.now());
    putThreadModel("ref_a", model);
    expect(threadsStore.getState().threads.get("ref_a")?.ref).toBe("ref_a");
  });
});
