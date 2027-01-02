import "fake-indexeddb/auto";
import type { CacheFence, ItemModel, OverlayItem, ThreadModel, ThreadReadResponse, Turn } from "@evener/appwire-client";
import {
  acquireThreadSubscription,
  ErrorTranscriptHistoryFailed,
  itemIsIdentityOnly,
  itemTextPresence,
  markItemIdentityOnly,
  markItemTextOmitted,
  pruneBackgroundHistoryBodies,
  WireError,
  wireItemToModel,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { callsTo } from "@evener/appwire-client/testing/fakeClient";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { renderHook, waitFor } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  openCachedOutline,
  outlineHydratorFor,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  markCacheSessionsDeleted,
  previewCachedThread,
  putThreadModel,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";
import {
  ClearOnFencePort,
  connectOutlineClient,
  connectSingleTurnOutlineClient,
  emitOverlayUpsert,
  FailingLookupPort,
  featureClient,
  flushUntil,
  GatedOpenPort,
  HUB,
  heldHistory,
  INCARNATION,
  itemFixture,
  previewResponse,
  type RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  seedCachedOutline,
  seedMixedCachedOutline,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
} from "./threads.outlineCacheTestUtils";

let REF = "";
let THREAD_ID = "";
let port: RecordingPort;

beforeEach(() => {
  ({ ref: REF, threadId: THREAD_ID, port } = resetOutlineTestEnv());
});

afterEach(() => {
  teardownOutlineTestEnv();
});

describe("cached outline open: store fences and repair", () => {
  it("holds an aliased window but cannot write through deletion of its sibling", async () => {
    await seedCachedOutline(port);
    const alias = `${REF}-alias`;
    const requestedRefs = [REF, alias];
    const seed = port.outlines[0];
    if (!seed) throw new Error("missing seed");
    expect(
      await port.putOutline({
        ...seed,
        meta: { ...seed.meta, requestedRefs },
        fence: await port.readFence(HUB, requestedRefs),
      }),
    ).toBe("applied");
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async () => {
        await port.deleteSessionsByRefs(HUB, [alias]);
        return responseFixture({ response: { replacedHeldHistory: true } });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    expect(fake.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toMatchObject([
      { heldSnapshot: { incarnation: INCARNATION, length: 40 } },
    ]);
    expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();

    fake.on("thread/read", () => responseFixture());
    fake.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD_ID } });
    await settleEntryTranscriptForTests(REF);
    expect((await port.getSessionByRef(HUB, alias)).session?.meta.requestedRefs).toEqual(requestedRefs);
  });

  it("never adopts rows from a mismatched incarnation", async () => {
    await seedCachedOutline(port);
    const captured = await port.getSessionByRef(HUB, REF);
    if (!captured.session) throw new Error("missing seed");
    const { meta } = captured.session;
    vi.spyOn(port, "getSessionByRef").mockResolvedValue({
      ...captured,
      session: {
        ...captured.session,
        meta: { ...meta, resolvedIdentity: { ...meta.resolvedIdentity, incarnation: "other" } },
      },
    });
    const fake = connectSingleTurnOutlineClient();
    await threadsStore.getState().ensureThread(REF);
    const reads = fake.calls.filter((call) => call.method === "thread/read");
    expect(reads).toHaveLength(1);
    expect(reads[0]?.params).not.toHaveProperty("heldSnapshot");
    expect(
      threadsStore
        .getState()
        .threads.get(REF)
        ?.turns.flatMap((t) => t.items.map((i) => i.id)),
    ).toEqual(["item_0"]);
  });

  it("confirms cached history without renewing an activity subscription", async () => {
    await seedCachedOutline(port);
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", ({ includeTurns }) => responseFixture({ response: { deltaOnly: includeTurns } }));
    });
    const activityLease = acquireThreadSubscription(fake, REF);
    try {
      await activityLease.ensure();
      const readsBefore = callsTo(fake, "thread/read");
      const lease = acquireBackgroundThread(REF);
      try {
        await lease.ready;
        const reads = fake.calls.filter((call) => call.method === "thread/read").slice(readsBefore);
        expect(reads.map((read) => read.params)).toMatchObject([
          { subscribe: false, includeTurns: true, heldSnapshot: { incarnation: INCARNATION, length: 40 } },
        ]);
        expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("item_cached");
      } finally {
        await lease.release();
      }
    } finally {
      activityLease.release();
    }
  });

  it("does not paint a superseded claim's cached outline over the newer answer", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ thread: { name: "Live" } }));
    });
    gated.holdGate();
    const staleEnsure = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => gated.gateReached, "the stale claim's cached-outline lookup");
    // A close/reopen releases the pane and claims the ref again while the
    // stale claim's lookup is still unsettled; the newer answer owns the pane.
    threadsStore.getState().releaseThread(REF);
    await threadsStore.getState().ensureThread(REF);
    gated.releaseGate();
    await staleEnsure;
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
    expect(fake.calls.filter((call) => call.method === "thread/read").length).toBeGreaterThanOrEqual(1);
  });

  it("restores the omitted-text and identity-only markers persisted beside a cached row", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items[0]?.textOmitted).toBe(true);
    expect(stored.session?.items[0]?.identityOnly).toBe(true);
    const opened = await openCachedOutline(featureClient(), REF);
    const item = opened?.model?.history?.turns[0]?.items[0];
    expect(item).toBeDefined();
    expect(itemTextPresence(item!)).toBe("omitted");
    expect(itemIsIdentityOnly(item!)).toBe(true);
  });

  it("refetches a full outline and heals a durable row poisoned with identity-only rows", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        return responseFixture({
          snapshot: { incarnation: INCARNATION, length: 41 },
          turns: [
            turnFixture("turn_1", [
              itemFixture({
                id: "item_healed",
                turnId: "turn_1",
                transcriptKey: "key_healed",
                position: { entry: 2, item: 0 },
                text: "healed body",
              }),
            ]),
          ],
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    expect(readCalls).toHaveLength(1);
    expect(readCalls[0]?.heldSnapshot).toBeUndefined();
    const shown = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(shown?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    expect(shown?.some((item) => item.text === "healed body")).toBe(true);

    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items.some((row) => row.identityOnly === true)).toBe(false);
    expect(stored.session?.items.some((row) => row.item.text === "healed body")).toBe(true);
    threadsStore.getState().releaseThread(REF);
  });

  it("never paints a durable row poisoned with identity-only rows as a preview", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    await previewCachedThread(REF);
    expect(threadsStore.getState().threads.has(REF)).toBe(false);
    releaseCachedThreadPreview(REF);
  });

  it("previews the intact rows of a cached outline that also holds an identity-only placeholder", async () => {
    await seedMixedCachedOutline(port);
    await previewCachedThread(REF);
    const preview = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(preview?.some((item) => item.text === "older intact reply")).toBe(true);
    expect(preview?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    releaseCachedThreadPreview(REF);
  });

  it.each(["fallback", "authoritative", "other-incarnation"])(
    "keeps an offline row after a fence timeout only for compatible fallback: %s",
    async (answer) => {
      const fence = await seedCachedOutline(port);
      await previewCachedThread(REF);
      const ids = () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      expect(ids()).toEqual(["item_cached"]);
      const validation = deferred<CacheFence>();
      vi.spyOn(port, "readFence").mockReturnValueOnce(validation.promise);
      const reads: unknown[] = [];
      const newer = itemFixture({ id: "newer", turnId: "turn_1", position: { entry: 9, item: 0 } });
      connectOutlineClient((client) => {
        client.on("thread/read", ({ heldSnapshot }) => {
          reads.push(heldSnapshot);
          return previewResponse(answer, newer);
        });
      });
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      try {
        const ready = threadsStore.getState().ensureThread(REF);
        releaseCachedThreadPreview(REF);
        await vi.advanceTimersByTimeAsync(49);
        expect(reads).toEqual([]);
        await vi.advanceTimersByTimeAsync(1);
        await ready;
        expect(reads).toEqual([undefined]);
        expect(ids()).toEqual(answer === "fallback" ? ["item_cached", "newer"] : ["newer"]);
      } finally {
        validation.resolve(fence);
        vi.useRealTimers();
      }
      await settleOutlineWritesForTests();
    },
  );

  it("keeps intact older cached rows when a poisoned repair read answers from the saved index", async () => {
    await seedMixedCachedOutline(port);

    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    let authoritative = false;
    let fallbackResponse: ThreadReadResponse | undefined;
    const parked = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        const response = responseFixture({
          snapshot: { incarnation: INCARNATION, length: authoritative ? 43 : 42 },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_new",
                turnId: "turn_2",
                text: "fallback latest",
                position: { entry: 3, item: 0 },
              }),
            ]),
          ],
          response: (authoritative
            ? { servedFrom: "live-daemon" }
            : {
                servedFrom: "saved-index",
                fallbackReason: "live-read-failed",
                bootGeneration: "daemonless",
              }) as never,
        });
        if (!authoritative) fallbackResponse = response;
        return authoritative ? response : parked.promise;
      });
    });

    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items)
          .some((item) => item.text === "older intact reply") === true,
      "the filtered cached preview",
    );
    const preview = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(preview?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    if (fallbackResponse === undefined) throw new Error("missing fallback response");
    parked.resolve(fallbackResponse);
    await ensuring;
    expect(readCalls).toHaveLength(1);
    expect(readCalls[0]?.heldSnapshot).toBeUndefined();
    const shown = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(shown?.some((item) => item.text === "older intact reply")).toBe(true);
    expect(shown?.some((item) => item.text === "fallback latest")).toBe(true);
    expect(shown?.some((item) => itemIsIdentityOnly(item))).toBe(false);

    authoritative = true;
    await threadsStore.getState().refreshThread(REF);
    const refreshed = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(refreshed?.some((item) => item.text === "fallback latest")).toBe(true);
    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items.some((row) => row.identityOnly === true)).toBe(false);
    expect(stored.session?.items.some((row) => row.item.text === "fallback latest")).toBe(true);
    threadsStore.getState().releaseThread(REF);
  });

  it("settles a poisoned cached open as failed when the repair read answers history-failed", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        throw new WireError("thread history failed", -32603, {
          evenerErrorInfo: ErrorTranscriptHistoryFailed,
        });
      });
    });
    const retries: Array<() => void> = [];
    const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
      retries.push(retry);
      return () => {};
    });
    try {
      const opening = threadsStore
        .getState()
        .ensureThread(REF)
        .catch(() => undefined);
      await flushUntil(() => readCalls.length === 1, "poisoned repair read");
      await nextMacrotask();
      // A settled open leaves nothing for the retry lifecycle to re-arm.
      for (const retry of retries.splice(0)) retry();
      await nextMacrotask();

      const current = threadsStore.getState().threads.get(REF);
      expect(readCalls).toHaveLength(1);
      expect(readCalls[0]?.heldSnapshot).toBeUndefined();
      expect(current?.history?.failed).toBeDefined();
      expect(current?.turns.flatMap((turn) => turn.items).some((item) => itemIsIdentityOnly(item)) ?? true).toBe(false);
      await opening;
    } finally {
      restoreScheduler();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("refreshes a pruned model with a full window instead of its identity rows as a held snapshot", async () => {
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        return responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                text: "fresh body",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_0",
              }),
            ]),
          ],
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const current = threadsStore.getState().threads.get(REF);
    if (current === undefined) throw new Error("missing model");
    putThreadModel(REF, pruneBackgroundHistoryBodies(current));
    await port.clear(HUB);
    const readsBefore = readCalls.length;
    await threadsStore.getState().refreshThread(REF);
    expect(readCalls.length).toBeGreaterThan(readsBefore);
    expect(readCalls[readsBefore]?.heldSnapshot).toBeUndefined();
    threadsStore.getState().releaseThread(REF);
  });

  it("restores the overlay persisted beside a cached outline", async () => {
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "cached notice",
    });
    const notice: OverlayItem = { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem };
    await seedCachedOutline(port, 40, {}, { "notice:3": notice });
    const opened = await openCachedOutline(featureClient(), REF);
    expect(opened?.model?.overlay?.["notice:3"]?.item.id).toBe("notice:3");
    const shown = opened?.model?.turns.flatMap((turn) => turn.items).find((item) => item.id === "notice:3");
    expect(shown?.text).toBe("cached notice");
  });

  it("persists an overlay notice so the next cached open paints it", async () => {
    await seedCachedOutline(port);
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint");
    parked.resolve(responseFixture());
    await ensuring;
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "live notice",
    });
    emitOverlayUpsert(fake, { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem });
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["notice:3"] !== undefined,
      "overlay applied",
    );
    let storedOverlay: Record<string, OverlayItem> | undefined;
    await waitFor(async () => {
      const stored = await port.getSessionByRef(HUB, REF);
      storedOverlay = stored.session?.meta.cachedHeader?.overlay;
      expect(storedOverlay?.["notice:3"]?.item.id).toBe("notice:3");
    });
    const reopened = await openCachedOutline(featureClient(), REF);
    expect(reopened?.model?.overlay?.["notice:3"]?.item.id).toBe("notice:3");
  });

  it("paints the cached overlay when a pane claims the ref", async () => {
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "cached notice",
    });
    await seedCachedOutline(
      port,
      40,
      {},
      {
        "notice:3": { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem },
      },
    );
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["notice:3"] !== undefined,
      "cached overlay paint",
    );
    const painted = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items)
      .find((item) => item.id === "notice:3");
    expect(painted?.text).toBe("cached notice");
    parked.resolve(responseFixture({ response: { deltaOnly: true } }));
    await ensuring;
    expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);
  });

  it.each(["deleted", "failed"])("settles a delayed cold open without retry: %s", async (outcome) => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const retries: number[] = [];
    const restore = installHydrationRetrySchedulerForTests((attempt) => {
      retries.push(attempt);
      return () => {};
    });
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => {
        throw new WireError("failed", -32603, { evenerErrorInfo: ErrorTranscriptHistoryFailed });
      });
    });
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    try {
      gated.holdGate();
      const opening = threadsStore.getState().ensureThread(REF);
      await vi.advanceTimersByTimeAsync(49);
      expect(gated.gateReached).toBe(true);
      if (outcome === "deleted") markCacheSessionsDeleted([REF]);
      await vi.advanceTimersByTimeAsync(1);
      gated.releaseGate();
      await vi.advanceTimersByTimeAsync(0);
      expect(retries).toEqual([]);
      await opening;
      expect(callsTo(fake, "thread/read")).toBe(outcome === "deleted" ? 0 : 1);
      const model = threadsStore.getState().threads.get(REF);
      if (outcome === "deleted") expect(model).toBeUndefined();
      else {
        expect(model?.history?.failed).toBeDefined();
        expect(model?.turns[0]?.items[0]?.id).toBe("item_cached");
      }
    } finally {
      gated.releaseGate();
      vi.useRealTimers();
      restore();
    }
  });

  it("starts the hub read before a stalled cached-outline lookup settles", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    let reads = 0;
    connectOutlineClient((client) => {
      client.on("thread/read", () => {
        reads += 1;
        return responseFixture({ thread: { name: "Live" } });
      });
    });
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => reads === 1, "the hub read");
    expect(gated.gateReached).toBe(true);
    await ensuring;
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
    gated.releaseGate();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("starts a foreground read over a pruned display before its cached lookup settles", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    let reads = 0;
    connectOutlineClient((client) => {
      client.on("thread/read", () => {
        reads += 1;
        return responseFixture({
          thread: { name: "Live" },
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                text: "fresh body",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_0",
              }),
            ]),
          ],
        });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    const live = threadsStore.getState().threads.get(REF);
    if (live === undefined) throw new Error("missing live model");
    threadsStore.getState().releaseThread(REF);
    putThreadModel(REF, pruneBackgroundHistoryBodies(live));
    reads = 0;
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => reads === 1, "the reopen read");
    expect(gated.gateReached).toBe(true);
    await ensuring;
    gated.releaseGate();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("discards a cached outline that arrives after the authoritative answer", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ thread: { name: "Live" } }));
    });
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Live", "the authoritative answer");
    await ensuring;
    expect(gated.gateReached).toBe(true);
    gated.releaseGate();
    await nextMacrotask();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("paints a cached outline that resolves before the authoritative answer", async () => {
    await seedCachedOutline(port);
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint");
    parked.resolve(responseFixture({ thread: { name: "Live" } }));
    await ensuring;
    const reads = fake.calls.filter((call) => call.method === "thread/read");
    expect(reads).toHaveLength(1);
    expect(reads[0]?.params).toMatchObject({ heldSnapshot: { incarnation: INCARNATION, length: 40 } });
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("discards a cached open whose fence a concurrent Clear changed", async () => {
    await seedCachedOutline(port);
    setTranscriptCachePortForTests(new ClearOnFencePort());
    const read = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => read.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => fake.calls.some((call) => call.method === "thread/read"), "network read");
    expect(threadsStore.getState().threads.get(REF)?.name).not.toBe("Cached");
    read.resolve(responseFixture({ response: { deltaOnly: true } }));
    await ensuring;
  });
});

describe("cache lookup failures", () => {
  it("adopts an in-memory outline session when the lookup fails", async () => {
    setTranscriptCachePortForTests(new FailingLookupPort());
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    expect(outlineSessionForTests(REF)?.cacheWritten).toBe(false);
    expect(outlineHydratorFor(REF)).toBeDefined();
  });
});

describe("legacy peers", () => {
  it("keep full reads and never touch the cache port", async () => {
    let params: { itemsView?: string; itemLimit?: number } | undefined;
    const fake = connectReadyFakeClient((client) => {
      client.on("thread/read", (readParams) => {
        params = readParams;
        return responseFixture();
      });
    });
    await threadsStore.getState().ensureThread(REF);
    expect(params?.itemsView).toBe("full");
    expect(params?.itemLimit).toBe(40);
    expect(port.writes).toHaveLength(0);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(fake.initializeResult?.features?.historyOutlineV1).not.toBe(true);
  });

  it("retries a refused outline read in the legacy full view", async () => {
    const views: string[] = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        views.push(params.itemsView ?? "");
        if (params.itemsView === "outline")
          throw new WireError("outline unsupported", -32602, { evenerErrorInfo: "outlineUnsupported" });
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_full", turnId: "turn_0" })])],
        });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    expect(views).toEqual(["outline", "full"]);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("item_full");
  });

  it("keeps a saved-index fallback out of session metadata", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { servedFrom: "saved-index", fallbackReason: "live-unavailable" } as never,
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();
  });
});

describe("outline normalization", () => {
  it("captures history as outline rows while the hydrator retains the complete body", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = outlineSessionForTests(REF);
    const bigText = "normalized body ".repeat(2000);
    const liveItem = wireItemToModel(
      itemFixture({ id: "item_norm", turnId: "turn_1", position: { entry: 2, item: 0 }, text: bigText }),
    );
    const withKey: ItemModel = { ...liveItem, transcriptKey: "key_norm", version: 1 };
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: [withKey] } as never];
    heldHistory(model, 41, [{ id: "turn_1", items: [withKey] }]);
    const normalized = captureOutlineHistory(REF, model, undefined, false);
    const item = normalized.history?.turns[0]?.items[0];
    expect(item?.bodyOmitted).toBe(true);
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_norm", version: 1 })?.text).toBe(bigText);
  });

  it("leaves bodies captured by an ordinary read evictable", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    const items = Array.from({ length: 201 }, (_, entry) => ({
      ...wireItemToModel(
        itemFixture({
          id: `item_${entry}`,
          turnId: "turn_0",
          position: { entry, item: 0 },
          type: "commandExecution",
          toolName: "read_file",
          argumentsJson: "{}",
          output: "x".repeat(600),
          transcriptKey: `key_${entry}`,
        }),
      ),
      transcriptKey: `key_${entry}`,
      version: 1,
    }));
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_0", items }] as never;
    heldHistory(model, 201, [{ id: "turn_0", items }]);
    captureOutlineHistory(REF, model);
    const oldest = items[0];
    if (oldest === undefined) throw new Error("missing oldest item");
    expect(outlineHydratorFor(REF)?.bodyFor(oldest)).toBeUndefined();
  });

  it("does not admit an outline skeleton as a complete body", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = outlineSessionForTests(REF);
    const skeleton = markItemIdentityOnly(
      markItemTextOmitted({
        id: "item_skel",
        turnId: "turn_1",
        type: "userMessage",
        text: "",
        transcriptKey: "key_skel",
        position: { entry: 2, item: 0 },
        version: 1,
      }),
    );
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: [skeleton] } as never];
    heldHistory(model, 41, [{ id: "turn_1", items: [skeleton] }]);
    captureOutlineHistory(REF, model, undefined, false);
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_skel", version: 1 })).toBeUndefined();
  });
});

describe("outline watches", () => {
  it("watchThread with includeTurns requests outline mode on an outline peer", async () => {
    let readParams: { itemsView?: string; includeTurns?: boolean; itemLimit?: number } | undefined;
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readParams = params;
        return responseFixture({
          response: { olderCursor: "older-1" },
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        });
      });
    });
    await threadsStore.getState().watchThread(REF, { includeTurns: true });
    expect(readParams).toMatchObject({ itemsView: "outline", includeTurns: true, itemLimit: 1000 });
  });

  it("keeps one outline page for a visible rich watch through commit and warm reopen", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const turns = Array.from({ length: 10 }, (_, turnIndex) =>
      turnFixture(
        `turn_${turnIndex}`,
        Array.from({ length: 6 }, (_, itemIndex) => {
          const entry = turnIndex * 6 + itemIndex;
          const isCall = itemIndex % 2 === 1;
          return itemFixture({
            id: `item_${entry}`,
            turnId: `turn_${turnIndex}`,
            position: { entry, item: 0 },
            transcriptKey: `key_${entry}`,
            text: isCall ? `call ${entry}` : `quote ${entry}`,
            ...(isCall ? { type: "commandExecution", toolName: "shell" } : {}),
          });
        }),
      ),
    );
    const expectedIds = turns.flatMap((turn) => (turn.items ?? []).map((item) => item.id));
    const total = expectedIds.length;
    const expectedTurnIds = turns.map((turn) => turn.id);
    const readParams: Array<{
      itemsView?: string;
      includeTurns?: boolean;
      itemLimit?: number;
      heldSnapshotLength?: number;
    }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({
          itemsView: params.itemsView,
          includeTurns: params.includeTurns,
          itemLimit: params.itemLimit,
          ...(params.heldSnapshot === undefined ? {} : { heldSnapshotLength: params.heldSnapshot.length }),
        });
        if (params.heldSnapshot !== undefined) {
          return responseFixture({
            turns: [],
            response: { deltaOnly: true, snapshot: { incarnation: INCARNATION, length: total } },
          });
        }
        return responseFixture({ turns, snapshot: { incarnation: INCARNATION, length: total } });
      });
    });
    const watched = () => threadsStore.getState().watchedThreads.get(REF);
    const shown = () => watched()?.turns.flatMap((turn) => turn.items);

    await threadsStore.getState().watchThread(REF, { includeTurns: true });
    await settleOutlineWritesForTests();
    expect(readParams[0]).toMatchObject({ itemsView: "outline", includeTurns: true, itemLimit: 1000 });
    expect(readParams[0]?.heldSnapshotLength).toBeUndefined();
    expect(shown()?.map((item) => item.id)).toEqual(expectedIds);
    expect(watched()?.turns.map((turn) => turn.id)).toEqual(expectedTurnIds);
    expect(shown()?.filter((item) => item.type === "commandExecution")).toHaveLength(30);

    threadsStore.getState().releaseWatchedThread(REF);
    await settleOutlineWritesForTests();
    expect(watched()).toBeUndefined();

    // This case exercises a cache hit before the online read deadline.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      await threadsStore.getState().watchThread(REF, { includeTurns: true });
    } finally {
      vi.useRealTimers();
    }
    await settleOutlineWritesForTests();
    expect(readParams).toHaveLength(2);
    expect(readParams[1]).toMatchObject({
      itemsView: "outline",
      includeTurns: true,
      itemLimit: 1000,
      heldSnapshotLength: total,
    });
    expect(shown()?.map((item) => item.id)).toEqual(expectedIds);
    expect(watched()?.turns.map((turn) => turn.id)).toEqual(expectedTurnIds);
  });

  it.each(["normal", "background"] as const)(
    "caps a %s thread tail at 40 items after its committed outline write",
    async (mode) => {
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
      setTranscriptCachePortForTests(disk);
      const rows = Array.from({ length: 60 }, (_, entry) =>
        itemFixture({
          id: `row_${entry}`,
          turnId: `turn_${Math.floor(entry / 6)}`,
          position: { entry, item: 0 },
          transcriptKey: `key_${entry}`,
        }),
      );
      connectOutlineClient((client) => {
        client.on("thread/read", () =>
          responseFixture({
            turns: turnsFromRows(rows),
            snapshot: { incarnation: INCARNATION, length: rows.length },
          }),
        );
      });
      let release: (() => Promise<void>) | undefined;
      if (mode === "normal") {
        await threadsStore.getState().ensureThread(REF);
      } else {
        const lease = acquireBackgroundThread(REF);
        release = () => lease.release();
        await lease.ready;
      }
      await settleOutlineWritesForTests();
      expect(
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items.map((item) => item.id)),
      ).toEqual(rows.slice(-40).map((row) => row.id));
      if (release) await release();
      else threadsStore.getState().releaseThread(REF);
    },
  );

  it("keeps a reopened earlier turn's newest row when the committed tail trims interleaved turns", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const row = (entry: number, turnId: string) =>
      itemFixture({
        id: `row_${entry}`,
        turnId,
        position: { entry, item: 0 },
        transcriptKey: `key_${entry}`,
        version: entry === 42 ? 2 : 1,
      });
    const turns: Turn[] = [
      {
        ...turnFixture("turn_reopened", [row(1, "turn_reopened"), row(42, "turn_reopened")]),
        version: 2,
      },
      turnFixture(
        "turn_tail",
        Array.from({ length: 40 }, (_, index) => row(index + 2, "turn_tail")),
      ),
    ];
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns,
          snapshot: { incarnation: INCARNATION, length: 42 },
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const model = threadsStore.getState().threads.get(REF);
    expect(model?.turns.map((turn) => turn.id)).toEqual(["turn_reopened", "turn_tail"]);
    expect(model?.turns[0]?.items.map((item) => item.position?.entry)).toEqual([42]);
    expect(model?.turns[1]?.items.map((item) => item.position?.entry)).toEqual(
      Array.from({ length: 39 }, (_, index) => index + 3),
    );
    const { result, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
    try {
      expect(result.current.olderPageKey).toBe("local:3:0:0");
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });
});
