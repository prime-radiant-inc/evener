// Task 6 recovery: durable v5 outline rows must survive a storage fault, a
// sibling clear with no broadcast, and an expired promotion, without falsely
// claiming freshness or resurrecting cleared content. Every case uses the real
// store, the real reducer and a real IndexedDB adapter.
import "fake-indexeddb/auto";
import type { AnyNotification } from "@evener/appwire-client";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { describe, expect, test, vi } from "vitest";
import { settleProjectionWorkForTests } from "../panes/session/composer/queue/testing/flushPendingTurnsProjection";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { setTranscriptCachePortForTests, transcriptCacheHubScope } from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  settleBackgroundTranscriptsForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";

const ref = "local:one";
const HUB = transcriptCacheHubScope();

function connectOutlineFake(selected: string, text: string): FakeClient {
  const fake = connectReadyFakeClient((client) => {
    client.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
    client.on("thread/read", (params) => {
      const response = currentRead(params.ref ?? selected);
      response.snapshot = { incarnation: "inc-1", length: 1 };
      response.thread.turns = [
        {
          id: "turn_1",
          itemsView: "full",
          status: "completed",
          version: 1,
          items: [
            {
              type: "agentMessage",
              id: "item-1",
              transcriptKey: "item-1",
              turnId: "turn_1",
              position: { entry: 1, item: 0 },
              version: 1,
              text,
            },
          ],
        },
      ];
      return { ...response, requestGeneration: params.requestGeneration };
    });
    client.on("thread/unsubscribe", () => ({}));
  });
  return fake;
}

async function storedTexts(port: IndexedDBTranscriptCachePort, selected: string): Promise<string[]> {
  const session = (await port.getSessionByRef(HUB, selected)).session;
  return (session?.items ?? []).map((row) => row.item.text ?? "");
}

describe("background transcript recovery", () => {
  test("foreground retry survives a completed background-only ownership lifetime", async () => {
    resetThreadsStoreForTests();
    const cache = new IndexedDBTranscriptCachePort({
      indexedDB: new IDBFactory(),
      keyRange: IDBKeyRange,
      databaseName: "foreground-retry-generation",
    });
    setTranscriptCachePortForTests(cache);
    const retries: Array<() => void> = [];
    const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
      let active = true;
      retries.push(() => {
        if (active) retry();
      });
      return () => {
        active = false;
      };
    });
    try {
      const fake = connectReadyFakeClient((client) => {
        client.on("thread/read", ({ ref: requested }) => currentRead(requested ?? ref));
        client.on("thread/unsubscribe", () => ({}));
      });
      const background = acquireBackgroundThread(ref);
      await background.ready;
      await background.release();
      expect(threadsStore.getState().threads.has(ref)).toBe(false);
      // No cached seed may hide the foreground transport failure.
      await cache.clear(HUB);
      let reads = 0;
      fake.on("thread/read", (params) => {
        if (++reads === 1) throw new Error("transient foreground read failure");
        return { ...currentRead(ref), requestGeneration: params.requestGeneration };
      });
      const opening = threadsStore
        .getState()
        .ensureThread(ref)
        .then(
          () => ({ ok: true }),
          (error: unknown) => ({ ok: false, error }),
        );
      await vi.waitFor(() => expect(retries).toHaveLength(1));
      retries[0]!();
      await expect(opening).resolves.toEqual({ ok: true });
      expect(reads).toBe(2);
      expect(
        threadsStore
          .getState()
          .threads.get(ref)
          ?.turns.flatMap((turn) => turn.items)
          .map((item) => item.text),
      ).toContain("alpha");
    } finally {
      restoreScheduler();
      resetThreadsStoreForTests();
      resetConnectionStoreForTests();
      cache.close();
    }
  });

  test("a sibling Clear of the outline cache lets a fresh explicit open re-cache under the new epoch", async () => {
    const selected = "local:sibling-clear";
    const factory = new IDBFactory();
    const databaseName = `sibling-clear-${crypto.randomUUID()}`;
    const entryCache = new IndexedDBTranscriptCachePort({ indexedDB: factory, keyRange: IDBKeyRange, databaseName });
    const sibling = new IndexedDBTranscriptCachePort({ indexedDB: factory, keyRange: IDBKeyRange, databaseName });
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(entryCache);
    try {
      connectOutlineFake(selected, "ENTRY_CLEAR_BODY");
      await threadsStore.getState().ensureThread(selected);
      await settleEntryTranscriptForTests(selected);
      expect(await storedTexts(entryCache, selected)).toContain("ENTRY_CLEAR_BODY");

      // Release the pane so the next explicit open is a fresh acquisition that
      // must re-hydrate.
      threadsStore.getState().releaseThread(selected);
      await settleBackgroundTranscriptsForTests();

      // A sibling Clear on the same database with no broadcast.
      await expect(sibling.clear(HUB)).resolves.toEqual({ committed: true, epoch: 1 });
      expect((await entryCache.getSessionByRef(HUB, selected)).session).toBeUndefined();

      // The fresh explicit foreground acquisition reads the new epoch, so it
      // caches again instead of carrying the pre-clear authority.
      await threadsStore.getState().ensureThread(selected);
      await settleEntryTranscriptForTests(selected);
      expect(await storedTexts(entryCache, selected)).toContain("ENTRY_CLEAR_BODY");
      expect((await entryCache.getSessionByRef(HUB, selected)).session?.meta.epoch).toBe(1);
    } finally {
      threadsStore.getState().releaseThread(selected);
      await settleBackgroundTranscriptsForTests();
      entryCache.close();
      sibling.close();
      resetThreadsStoreForTests();
      await new Promise<void>((resolve) => {
        const request = factory.deleteDatabase(databaseName);
        request.onsuccess = () => resolve();
        request.onerror = () => resolve();
      });
    }
  });

  test("a sibling Clear leaves an alive foreground holder uncached and does not restart caching", async () => {
    const selected = "local:sibling-holder";
    const factory = new IDBFactory();
    const databaseName = `sibling-holder-${crypto.randomUUID()}`;
    const entryCache = new IndexedDBTranscriptCachePort({ indexedDB: factory, keyRange: IDBKeyRange, databaseName });
    const sibling = new IndexedDBTranscriptCachePort({ indexedDB: factory, keyRange: IDBKeyRange, databaseName });
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(entryCache);
    let putSpy: ReturnType<typeof vi.spyOn> | undefined;
    try {
      const fake = connectOutlineFake(selected, "SIBLING_HOLDER_BODY");
      await threadsStore.getState().ensureThread(selected);
      await settleEntryTranscriptForTests(selected);
      expect(await storedTexts(entryCache, selected)).toContain("SIBLING_HOLDER_BODY");

      // A sibling Clear with no broadcast while the foreground holder stays alive.
      await expect(sibling.clear(HUB)).resolves.toEqual({ committed: true, epoch: 1 });
      expect((await entryCache.getSessionByRef(HUB, selected)).session).toBeUndefined();

      // Re-entering with the holder alive neither hydrates nor restarts caching.
      await threadsStore.getState().ensureThread(selected);
      await settleBackgroundTranscriptsForTests();
      expect((await entryCache.getSessionByRef(HUB, selected)).session).toBeUndefined();
      expect(threadsStore.getState().threads.get(selected)).toBeDefined();

      // A real persistence attempt under the old (pre-sibling-Clear) epoch is
      // refused: the sibling Clear's durable fence stands without a new
      // acquisition, while the readable model is retained. Record the write
      // outcomes so an empty cache is proved a refused write, not a write never
      // attempted.
      const threadId = threadsStore.getState().threads.get(selected)?.threadId;
      if (!threadId) throw new Error("expected the held model");
      const outcomes: string[] = [];
      const realPut = entryCache.putOutline.bind(entryCache);
      putSpy = vi.spyOn(entryCache, "putOutline").mockImplementation(async (write) => {
        const outcome = await realPut(write);
        outcomes.push(outcome);
        return outcome;
      });
      fake.emitNotification({
        method: "history/updated",
        params: {
          ref: selected,
          threadId,
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length: 2 },
          turns: [{ id: "holder-live", status: "completed", itemsView: "full", version: 2, items: [] }],
          items: [
            {
              type: "agentMessage",
              id: "holder-live-item",
              transcriptKey: "holder-live-item",
              turnId: "holder-live",
              version: 2,
              status: "completed",
              text: "HOLDER_LIVE_BODY",
              position: { entry: 2, item: 0 },
            },
          ],
        },
      } as AnyNotification);
      await settleEntryTranscriptForTests(selected);
      await settleBackgroundTranscriptsForTests();
      expect(JSON.stringify(threadsStore.getState().threads.get(selected) ?? null)).toContain("HOLDER_LIVE_BODY");
      await vi.waitFor(() => expect(outcomes).toContain("stale-fence"), { timeout: 2_000 });
      expect((await entryCache.getSessionByRef(HUB, selected)).session).toBeUndefined();
      expect(await entryCache.count(HUB)).toBe(0);
      expect(threadsStore.getState().threads.get(selected)).toBeDefined();
    } finally {
      putSpy?.mockRestore();
      threadsStore.getState().releaseThread(selected);
      await settleBackgroundTranscriptsForTests();
      entryCache.close();
      sibling.close();
      resetThreadsStoreForTests();
      await new Promise<void>((resolve) => {
        const request = factory.deleteDatabase(databaseName);
        request.onsuccess = () => resolve();
        request.onerror = () => resolve();
      });
    }
  });
});

describe("accepted-copy journal replay", () => {
  // RoboRev on 1973ead74e: the end-disposition read caches the replay key
  // BEFORE the journal ask resolves. A transient failure must not leave the
  // memo claimed, or every later read with the same identities skips the
  // journal forever and an off-line-delivered copy stays a Delivering row.
  test("a failed journal ask does not block the next end-disposition read's re-ask", { timeout: 30_000 }, async () => {
    resetThreadsStoreForTests();
    const selected = "local:replay-retry";
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => "m1",
      databaseName: `replay-outbox-${crypto.randomUUID()}`,
    });
    await storage.enqueueIntent({
      targetRef: selected,
      method: "turn/queue",
      payload: { ref: selected, input: [{ type: "text", text: "offline send" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "offline send" }] },
    });
    await storage.markAttempted("m1");
    await storage.settleReceipt("m1", "pending");
    setMutationStorageForTests(storage);
    const cache = new IndexedDBTranscriptCachePort({
      indexedDB: new IDBFactory(),
      keyRange: IDBKeyRange,
      databaseName: "replay-retry",
    });
    setTranscriptCachePortForTests(cache);
    try {
      const fake = new FakeClient("ready");
      fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
      fake.on("thread/read", (params) => {
        const response = currentRead(params.ref ?? selected);
        response.snapshot = { incarnation: "inc-1", length: 1 };
        response.thread.evener.mutationStateAuthoritative = true;
        response.thread.turns = [
          {
            id: "turn_recipient",
            itemsView: "full",
            status: "completed",
            version: 1,
            items: [
              {
                type: "userMessage",
                id: "item-other",
                turnId: "turn_recipient",
                clientMutationId: "m-other",
                version: 1,
                text: "delivered elsewhere",
              },
            ],
          },
        ];
        return { ...response, requestGeneration: params.requestGeneration };
      });
      fake.on("thread/unsubscribe", () => ({}));
      let queueCalls = 0;
      let failJournal = true;
      let heldThreadId = "";
      const listOptimistic = storage.listOptimistic.bind(storage);
      let wedgeStorage = false;
      let wedgedReads = 0;
      vi.spyOn(storage, "listOptimistic").mockImplementation(async (ref) => {
        if (wedgeStorage) {
          wedgedReads += 1;
          throw new Error("the database is busy");
        }
        return listOptimistic(ref);
      });
      fake.on("turn/queue", () => {
        queueCalls += 1;
        if (failJournal) throw new Error("journal busy");
        return {
          receipt: {
            clientMutationId: "m1",
            disposition: "replayed",
            threadId: heldThreadId,
            projectionState: "reflected",
          },
        };
      });
      connectionStore.getState().connect(fake);
      await threadsStore.getState().ensureThread(selected);
      const threadId = threadsStore.getState().threads.get(selected)?.threadId;
      if (!threadId) throw new Error("expected the held model");
      heldThreadId = threadId;

      // A hydration replay may already have asked before the end disposition
      // arrives; count from wherever that leaves the journal.
      await settleProjectionWorkForTests();
      const attemptsBeforeEnd = queueCalls;

      // The end disposition consults the replay memo: its ask fails under
      // transient backpressure, so the memo it claimed must be reopened for
      // the next read.
      await threadsStore.getState().refreshThread(selected);
      await vi.waitFor(() => expect(queueCalls).toBe(attemptsBeforeEnd + 1));
      expect(await storage.getOptimistic("m1")).toBeDefined();

      // A storage read that fails during the end-disposition replay proves
      // nothing: the memo it claimed must reopen for the next read too, or
      // the copy stays stuck once storage recovers.
      wedgeStorage = true;
      failJournal = false;
      await threadsStore
        .getState()
        .refreshThread(selected)
        .catch(() => undefined);
      await vi.waitFor(() => expect(wedgedReads).toBeGreaterThan(0));
      await settleProjectionWorkForTests();
      expect(queueCalls).toBe(attemptsBeforeEnd + 1);
      wedgeStorage = false;
      expect(await storage.getOptimistic("m1")).toBeDefined();

      // A second end disposition with the SAME authoritative identities must
      // ask the journal again, not skip on the memo the failed pass claimed.
      await threadsStore.getState().refreshThread(selected);
      await vi.waitFor(() => expect(queueCalls).toBe(attemptsBeforeEnd + 2), { timeout: 10_000 });
      await vi.waitFor(
        async () => {
          expect(await storage.getOptimistic("m1")).toBeUndefined();
        },
        { timeout: 10_000 },
      );
    } finally {
      threadsStore.getState().releaseThread(selected);
      storage.close();
      cache.close();
      resetThreadsStoreForTests();
    }
  });

  test("an authoritative read retires an accepted copy whose session instance was replaced", {
    timeout: 30_000,
  }, async () => {
    resetThreadsStoreForTests();
    const selected = "local:replaced-instance";
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => "m1",
      databaseName: `replay-outbox-${crypto.randomUUID()}`,
    });
    await storage.enqueueIntent({
      targetRef: selected,
      // Enqueued against the ORIGINAL instance; another client's clear
      // replaced it before this client came back online.
      instanceId: "instance-original",
      threadId: "thr_replaced",
      method: "turn/queue",
      payload: { ref: selected, input: [{ type: "text", text: "offline send" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "offline send" }] },
    });
    await storage.markAttempted("m1");
    await storage.settleReceipt("m1", "pending");
    setMutationStorageForTests(storage);
    const cache = new IndexedDBTranscriptCachePort({
      indexedDB: new IDBFactory(),
      keyRange: IDBKeyRange,
      databaseName: "replaced-instance",
    });
    setTranscriptCachePortForTests(cache);
    try {
      const fake = new FakeClient("ready");
      fake.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
      fake.on("thread/read", (params) => {
        const response = currentRead(params.ref ?? selected);
        response.snapshot = { incarnation: "inc-1", length: 1 };
        response.thread.evener.mutationStateAuthoritative = true;
        // The daemon now presents the REPLACEMENT instance.
        response.thread.evener.instanceId = "instance-replacement";
        response.thread.turns = [
          {
            id: "turn_recipient",
            itemsView: "full",
            status: "completed",
            version: 1,
            items: [
              {
                type: "userMessage",
                id: "item-other",
                turnId: "turn_recipient",
                clientMutationId: "m-other",
                version: 1,
                text: "delivered elsewhere",
              },
            ],
          },
        ];
        return { ...response, requestGeneration: params.requestGeneration };
      });
      fake.on("thread/unsubscribe", () => ({}));
      connectionStore.getState().connect(fake);
      await threadsStore.getState().ensureThread(selected);

      // The authoritative read proves the session this copy was enqueued
      // against no longer exists, so the copy retires rather than waiting
      // for a replay the replacement's fence will always reject.
      await vi.waitFor(
        async () => {
          expect(await storage.getOptimistic("m1")).toBeUndefined();
        },
        { timeout: 10_000 },
      );
    } finally {
      threadsStore.getState().releaseThread(selected);
      storage.close();
      cache.close();
      resetThreadsStoreForTests();
    }
  });
});
