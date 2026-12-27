import { deferred } from "@evener/appwire-client/testing/deferred";
import { appliedReceipt } from "../mutationReceiptTestUtils";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES, testThread } from "../threadTestUtils";
import "fake-indexeddb/auto";
import "../testing/cloneableBlob";
import {
  type AnyNotification,
  ErrorTranscriptHistoryFailed,
  hydrateThread,
  type InputAttachment,
  type InputItem,
  type MethodName,
  type NotesHumanSetResponse,
  RequestTimeoutError,
  type ThreadReadResponse,
  WireError,
} from "@evener/appwire-client";
import { projectPendingMessages } from "@evener/appwire-client/state/mutation";
import { answerRequests, type FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { provenanceChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { clearDraft, readComposerDraft, writeDraft } from "../panes/session/composer/draft";
import { resetPendingTurnsStoreForTests, usePendingMessages } from "../panes/session/composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "../panes/session/composer/queue/testing/flushPendingTurnsProjection";
import { resetSubagentModuleStoreForTests } from "../panes/session/transcript/tools/subagentModuleStore";
import { resetWorkspaceStoreForTests, workspaceStore } from "../shell/workspace";
import { AttachmentPreviewUrlCache, attachmentPreviewUrls } from "./attachmentHydration";
import { resetConnectionStoreForTests } from "./connection";
import { editHumanNote, syncHumanNote, useHumanNoteDraft } from "./humanNoteDrafts";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import type { MutationRecoveryRecord } from "./mutationOutbox";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import {
  emitAtResponseCut,
  markResponseCut,
  runScheduledHydrationRetry,
  type ScheduledHydrationRetry,
  scheduledHydrationRetries,
} from "./threadHydrationTestUtils";
import {
  acquireBackgroundThread,
  consumedQueueEntriesFor,
  installHydrationRetrySchedulerForTests,
  readMutationPersistence,
  resetThreadsStoreForTests,
  retryBlockedMutation,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import { ConflictError } from "./threadsErrors";
import {
  clearResponse,
  connectMutationClient,
  ensureActiveMutationTarget,
  flushIndexedDBUntil,
  flushUntil,
  mutationReceipt,
  nextHandledRequest,
  readResponse,
  settleCallerContinuations,
} from "./threadsSessionActionsTestUtils";

let restoreHydrationRetryScheduler: (() => void) | null = null;

let cache: IndexedDBTranscriptCachePort;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  resetSubagentModuleStoreForTests();
  scheduledHydrationRetries.length = 0;
  restoreHydrationRetryScheduler = installHydrationRetrySchedulerForTests((attempt, retry) => {
    const scheduled: ScheduledHydrationRetry = { attempt, retry, cancelled: false };
    scheduledHydrationRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  // The original mutation-database reset runs only on this imported fake IDB.
  expect(indexedDB).toBeInstanceOf(IDBFactory);
  await deleteMutationDatabase();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `session-actions-entry-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});

afterEach(() => {
  cleanup();
  restoreHydrationRetryScheduler?.();
  restoreHydrationRetryScheduler = null;
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});

describe("Manager start-time projection", () => {
  const ref = "local:historical";

  test.each([true, false, undefined])(
    "Manager %s refresh retains identity, loaded pages and draft through reconnect",
    async (manager) => {
      const fake = connectFakeClient();
      let name = "name-before";
      const turn = (entry: number) => ({
        id: `turn_${entry}`,
        status: "completed",
        itemsView: "fragment",
        items: [
          {
            id: `item_${entry}`,
            transcriptKey: `entry-${entry}/item-0`,
            turnId: `turn_${entry}`,
            type: "agentMessage",
            text: `sentinel-${entry}`,
            version: entry,
            position: { entry, item: 0 },
          },
        ],
      });
      fake.on("thread/read", () => ({
        ...readResponse(ref, {
          name,
          turns: [turn(30)],
          evener: {
            ref,
            capabilities: CAPABILITIES,
            queue: {},
            manager,
          },
        }),
        snapshot: { incarnation: "inc-1", length: 31 },
        olderCursor: "page-2",
      }));
      fake.on("thread/turns/list", ({ cursor }) => ({
        data: [turn(cursor === "page-2" ? 20 : 10)],
        nextCursor: cursor === "page-2" ? "page-3" : undefined,
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc-1", length: 31 },
      }));
      await threadsStore.getState().ensureThread(ref);
      await threadsStore.getState().loadOlderTurns(ref);
      await threadsStore.getState().loadOlderTurns(ref);
      writeDraft(ref, "unsent-sentinel");
      const retained = () => {
        expect(threadsStore.getState().threads.get(ref)).toMatchObject({
          ref,
          instanceId: `thr_${ref}`,
          manager: manager === true,
        });
        expect(
          threadsStore
            .getState()
            .threads.get(ref)
            ?.turns.flatMap((item) => item.items)
            .map((item) => item.id),
        ).toEqual(["item_10", "item_20", "item_30"]);
        expect(
          threadsStore
            .getState()
            .threads.get(ref)
            ?.turns.flatMap((item) => item.items)
            .find((item) => item.id === "item_10")?.text,
        ).toBe("sentinel-10");
        expect(readComposerDraft(ref).text).toBe("unsent-sentinel");
      };
      retained();
      name = "name-after-resync";
      fake.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: `thr_${ref}` } });
      await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe(name));
      retained();
      fake.emitStateChange("reconnecting");
      name = "name-after-reconnect";
      fake.emitReady();
      await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe(name));
      // Reconnect deliberately starts a fresh transcript baseline. An epochless
      // hint does not, and must retain every loaded page.
      expect(readComposerDraft(ref).text).toBe("unsent-sentinel");
      expect(
        threadsStore
          .getState()
          .threads.get(ref)
          ?.turns.flatMap((turn) => turn.items)
          .map((item) => item.id),
      ).toEqual(["item_30"]);
      await threadsStore.getState().loadOlderTurns(ref);
      await threadsStore.getState().loadOlderTurns(ref);
      retained();
      clearDraft(ref);
    },
  );

  test("Manager subscriber hint during an in-flight read gets the latest session projection", async () => {
    const fake = connectFakeClient();
    const reading = deferred<void>();
    const held = deferred<ThreadReadResponse>();
    fake.on("thread/read", () => {
      reading.resolve();
      return held.promise;
    });
    const opening = threadsStore.getState().ensureThread(ref);
    await reading.promise;
    fake.on("thread/read", () =>
      readResponse(ref, {
        name: "latest-session-name",
        evener: {
          ref,
          capabilities: CAPABILITIES,
          queue: {},
          manager: true,
        },
      }),
    );
    fake.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: `thr_${ref}` } });
    held.resolve(
      readResponse(ref, {
        evener: { ref, capabilities: CAPABILITIES, queue: {}, manager: true },
      }),
    );
    await opening;
    await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe("latest-session-name"));
    expect(threadsStore.getState().threads.get(ref)?.manager).toBe(true);
    expect(fake.calls.filter((call) => call.method === "thread/read").length).toBeGreaterThanOrEqual(2);
  });

  test("Manager start flag survives a subsequent repository publication", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse(ref, { evener: { ref, capabilities: CAPABILITIES, queue: {}, manager: true } }),
    );
    await threadsStore.getState().ensureThread(ref);
    expect(threadsStore.getState().threads.get(ref)?.manager).toBe(true);
    fake.emitNotification({
      method: "thread/status/changed",
      params: { ref, threadId: `thr_${ref}`, status: { type: "active" } },
    });
    await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("active"));
    expect(threadsStore.getState().threads.get(ref)).toMatchObject({ ref, manager: true });
  });
});

test("an ignored history frame keeps the accepted copy until a visible item settles it", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  const outbox = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "hello" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "hello" }] },
  });
  await storage.markAttempted(outbox.clientMutationId);
  expect(await storage.settleReceipt(outbox.clientMutationId, "pending")).toBe(true);
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");
  const settleSpy = vi.spyOn(storage, "settleApplied");

  const history = (epoch: number, bootGeneration = "1") => ({
    method: "history/updated" as const,
    params: {
      threadId: "thr_ref_a",
      ref: "ref_a",
      bootGeneration,
      epoch,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: "turn_m1", status: "inProgress", itemsView: "full", version: 1 }],
      items: [
        {
          id: "item_m1",
          turnId: "turn_m1",
          type: "userMessage",
          text: "hello",
          clientMutationId: "m1",
          version: 1,
        },
      ],
    },
  });

  // An older epoch is ignored by the history state machine, so the item never
  // enters the model. Settlement must not delete the only pending copy.
  fake.emitNotification(history(0));
  await flushIndexedDBUntil(() => false);
  expect(settleSpy).not.toHaveBeenCalled();
  expect(await storage.getOptimistic("m1")).toBeDefined();

  // An older boot generation is ignored by the same state machine even at an
  // equal epoch: its snapshot is from a daemon this history already replaced,
  // so the frame proves nothing about what the current transcript holds.
  fake.emitNotification(history(1, "0"));
  await flushIndexedDBUntil(() => false);
  expect(settleSpy).not.toHaveBeenCalled();
  expect(await storage.getOptimistic("m1")).toBeDefined();

  // The same item on the current epoch becomes visible, and only then settles.
  fake.emitNotification(history(1));
  await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1")) === undefined);
  expect(await storage.getOptimistic("m1")).toBeUndefined();
  storage.close();
});

test("a failed history read keeps the accepted copy when a frame names its identity", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  const outbox = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "hello" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "hello" }] },
  });
  await storage.markAttempted(outbox.clientMutationId);
  expect(await storage.settleReceipt(outbox.clientMutationId, "pending")).toBe(true);
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");
  fake.on("thread/read", () => {
    throw new WireError("thread history failed", -32603, {
      evenerErrorInfo: ErrorTranscriptHistoryFailed,
    });
  });
  await expect(threadsStore.getState().refreshThread("ref_a")).rejects.toThrow();
  await waitFor(() => expect(threadsStore.getState().threads.get("ref_a")?.history?.failed).toBeDefined());
  const settleSpy = vi.spyOn(storage, "settleApplied");

  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: "thr_ref_a",
      ref: "ref_a",
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: "turn_m1", status: "inProgress", itemsView: "full", version: 1 }],
      items: [
        {
          id: "item_m1",
          turnId: "turn_m1",
          type: "userMessage",
          text: "hello",
          clientMutationId: "m1",
          version: 1,
        },
      ],
    },
  });
  await flushIndexedDBUntil(() => false);
  expect(settleSpy).not.toHaveBeenCalled();
  expect(await storage.getOptimistic("m1")).toBeDefined();
  storage.close();
});

test("an authoritative hydration keeps the confirmed queue lineage on the retained copy", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "queued" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "queued" }] },
  });
  await storage.markAttempted("m1");
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 1 },
        pendingMutations: [
          {
            clientMutationId: "m1",
            method: "turn/queue",
            executionState: "accepted",
            projectionState: "pending",
            queueEntryIds: ["q1"],
          },
        ],
      },
    }),
  );
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1"))?.queueEntryIds?.[0] === "q1");

  expect((await storage.getOptimistic("m1"))?.queueEntryIds).toEqual(["q1"]);
  storage.close();
});

test("a queue frame during a read keeps the published snapshot stale", async () => {
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 1 },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");
  expect(threadsStore.getState().mutationSnapshotRefs.has("ref_a")).toBe(true);

  const read = deferred<ThreadReadResponse>();
  const started = deferred<void>();
  fake.on("thread/read", () => {
    started.resolve();
    return read.promise;
  });
  const reading = threadsStore.getState().refreshThread("ref_a");
  await started.promise;
  fake.emitNotification({
    method: "thread/queueChanged",
    params: { threadId: "thr_ref_a", ref: "ref_a", queue: { revision: 2 } },
  });
  read.resolve(
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 2 },
      },
    }),
  );
  await reading;

  expect(threadsStore.getState().mutationSnapshotRefs.has("ref_a")).toBe(false);
});

test("a queue frame keeps the content of a consumed row this client never owned", async () => {
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 1, depth: 1, ids: ["q1"], clientMutationIds: ["m9"], texts: ["queued elsewhere"] },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");

  const read = deferred<ThreadReadResponse>();
  const started = deferred<void>();
  fake.on("thread/read", () => {
    started.resolve();
    return read.promise;
  });
  const reading = threadsStore.getState().refreshThread("ref_a");
  await started.promise;
  fake.emitNotification({
    method: "thread/queueChanged",
    params: {
      threadId: "thr_ref_a",
      ref: "ref_a",
      queue: { revision: 2, depth: 0, ids: [] },
      consumedClientMutationIds: ["m9"],
    },
  });
  read.resolve(
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 2, depth: 0, ids: [] },
      },
    }),
  );
  await reading;

  expect(consumedQueueEntriesFor("ref_a")).toEqual([
    expect.objectContaining({ entryId: "q1", text: "queued elsewhere" }),
  ]);
  expect(consumedQueueEntriesFor("ref_a")).toBe(consumedQueueEntriesFor("ref_a"));
});

test("a queue frame keeps the content of a row a promotion removed without naming it", async () => {
  // An older daemon omits consumedClientMutationIds on promotion. The message
  // is no longer queued and nothing records it here, so the disappearance is
  // the only evidence it left the queue. Without carrying it the row vanishes
  // for the rest of the delivery wait.
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const sweep = vi.spyOn(storage, "retireDeliveredPromoteRecoveries");
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 1, depth: 1, ids: ["q1"], clientMutationIds: ["m9"], texts: ["queued elsewhere"] },
      },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");

  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: { revision: 2 } },
      turns: [
        {
          id: "t1",
          status: "completed",
          itemsView: "full",
          items: [
            {
              id: "i1",
              turnId: "t1",
              type: "userMessage",
              text: "queued elsewhere",
              clientMutationId: "m9",
              version: 1,
            },
          ],
        },
      ],
    }),
  );
  fake.emitNotification({
    method: "thread/queueChanged",
    params: {
      threadId: "thr_ref_a",
      ref: "ref_a",
      queue: { revision: 2, depth: 0, ids: [] },
    },
  });

  expect(consumedQueueEntriesFor("ref_a")).toEqual([
    expect.objectContaining({ entryId: "q1", text: "queued elsewhere" }),
  ]);
  await flushUntil(() => consumedQueueEntriesFor("ref_a").length === 0);
  expect(consumedQueueEntriesFor("ref_a")).toHaveLength(0);
  expect(sweep).toHaveBeenCalledWith("ref_a", new Set(["m9"]));
  sweep.mockClear();
  fake.emitNotification(provenanceChangedNotification({ threadId: "thr_ref_a", ref: "ref_a" }, 1));
  expect(sweep).not.toHaveBeenCalled();
});

// A cancellation from an older daemon names no consumed ids at all, so no
// consumed frame ever carried the entry. Its only evidence is the provenance
// state's retired input list, which must settle the retained copy on its own
// or the canceled message stays an actionless Delivering row until reconnect.
test("a retired input settles a retained copy no consumed frame named", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m9" });
  await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", clientMutationId: "m9", input: [{ type: "text", text: "queued elsewhere" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "queued elsewhere" }] },
  });
  await storage.markAttempted("m9");
  expect(await storage.settleReceipt("m9", "pending", ["q1"])).toBe(true);
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 1 },
        pendingMutations: [],
      },
    }),
  );
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  // The daemon retires the input with no queue frame: an older daemon's
  // cancellation looks exactly like this.
  const owner = { threadId: "thr_ref_a", ref: "ref_a" };
  fake.emitNotification(provenanceChangedNotification(owner, 1, ["client:other"]));
  expect(await storage.getOptimistic("m9")).toBeDefined();
  fake.emitNotification(provenanceChangedNotification(owner, 2, ["client:m9"]));
  await flushIndexedDBUntil(async () => (await storage.getOptimistic("m9")) === undefined);

  expect(await storage.getOptimistic("m9")).toBeUndefined();
});

test("an authoritative hydration retires an absent retained queue source", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "queued" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "queued" }] },
  });
  await storage.markAttempted("m1");
  expect(await storage.settleReceipt("m1", "pending", ["q1"])).toBe(true);
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        mutationStateAuthoritative: true,
        queue: { revision: 2 },
        pendingMutations: [],
      },
      turns: [
        {
          id: "turn_replacement",
          status: "completed",
          itemsView: "full",
          items: [
            {
              id: "item_replacement",
              turnId: "turn_replacement",
              type: "userMessage",
              text: "queued",
              clientMutationId: "replacement",
              version: 1,
            },
          ],
        },
      ],
    }),
  );
  fake.on("turn/queue", (params) => ({
    receipt: { ...mutationReceipt(params.clientMutationId), projectionState: "removed" },
  }));
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1")) === undefined);

  expect(await storage.getOptimistic("m1")).toBeUndefined();
  storage.close();
});

test("queue evidence keeps the accepted display copy without settling it", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");
  const outbox = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "hello" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "hello" }] },
  });
  await storage.markAttempted(outbox.clientMutationId);
  expect(await storage.settleReceipt(outbox.clientMutationId, "pending")).toBe(true);
  expect(await storage.getOptimistic(outbox.clientMutationId)).toBeDefined();
  const settleSpy = vi.spyOn(storage, "settleApplied");

  fake.emitNotification({
    method: "thread/queueChanged",
    params: {
      threadId: "thr_ref_a",
      ref: "ref_a",
      queue: {
        revision: 1,
        depth: 1,
        ids: ["q1"],
        clientMutationIds: ["m1"],
        texts: ["hello"],
        preview: ["hello"],
      },
    },
  });
  await flushIndexedDBUntil(() => false);
  expect(settleSpy).not.toHaveBeenCalled();
  expect(await storage.getOptimistic("m1")).toBeDefined();
  storage.close();
});

describe("useThreadsStore session actions (setModel/setReasoningEffort/setGoal/rename/compact/shutdown/clearThread/forkFromTurn)", () => {
  test("setModel sends thread/model/set with {ref, modelProvider, model}", async () => {
    const fake = connectFakeClient();
    fake.on("thread/model/set", () => ({}));

    await threadsStore.getState().setModel("ref_a", "anthropic", "claude-opus-4-1");

    const call = fake.calls.find((c) => c.method === "thread/model/set");
    expect(call?.params).toEqual({ ref: "ref_a", modelProvider: "anthropic", model: "claude-opus-4-1" });
  });

  test("setVisionModel sends thread/vision-model/set with {ref, visionModel}", async () => {
    const fake = connectFakeClient();
    fake.on("thread/vision-model/set", () => ({}));

    await threadsStore.getState().setVisionModel("ref_a", "off");

    const call = fake.calls.find((c) => c.method === "thread/vision-model/set");
    expect(call?.params).toEqual({ ref: "ref_a", visionModel: "off" });
  });

  test("setVisionModel maps a Conflict rejection to ConflictError", async () => {
    const fake = connectFakeClient();
    fake.on("thread/vision-model/set", () => {
      throw new WireError("vision model unavailable", -32013, { evenerErrorInfo: "conflict" });
    });

    await expect(threadsStore.getState().setVisionModel("ref_a", "off")).rejects.toBeInstanceOf(ConflictError);
  });

  test("setReasoningEffort sends thread/reasoning-effort/set with {ref, reasoningEffort: level}", async () => {
    const fake = connectFakeClient();
    fake.on("thread/reasoning-effort/set", () => ({}));

    await threadsStore.getState().setReasoningEffort("ref_a", "high");

    const call = fake.calls.find((c) => c.method === "thread/reasoning-effort/set");
    expect(call?.params).toEqual({ ref: "ref_a", reasoningEffort: "high" });
  });

  test("setGoal sends goal/set and commits the successful result to the tracked model", async () => {
    const fake = connectFakeClient();
    fake.on("goal/set", () => ({ started: true }));

    threadsStore.setState({
      threads: new Map([["ref_a", hydrateThread(readResponse("ref_a"), "ref_a", 1000)]]),
    });

    const result = await threadsStore.getState().setGoal("ref_a", "ship wave 5");

    const call = fake.calls.find((c) => c.method === "goal/set");
    expect(call?.params).toEqual({ ref: "ref_a", objective: "ship wave 5" });
    expect(result).toEqual({ started: true });
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual({
      objective: "ship wave 5",
      status: "active",
      iterations: 0,
    });

    await threadsStore.getState().setGoal("ref_a", "");
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toBeNull();
  });

  test("setGoal does not overwrite a newer accepted goal notification in either tracked map", async () => {
    const fake = connectFakeClient();
    let resolveSetGoal: (response: { started: boolean }) => void = () => {
      throw new Error("goal/set handler was not reached");
    };
    const requestReachedHandler = nextHandledRequest(
      fake,
      "goal/set",
      () =>
        new Promise((resolve) => {
          resolveSetGoal = resolve;
        }),
    );

    const model = hydrateThread(readResponse("ref_a"), "ref_a", 1000);
    threadsStore.setState({
      threads: new Map([["ref_a", model]]),
      watchedThreads: new Map([["ref_a", model]]),
    });

    const pending = threadsStore.getState().setGoal("ref_a", "local objective");
    await requestReachedHandler;

    const pushedGoal = { objective: "newer pushed objective", status: "active", iterations: 4 };
    fake.emitNotification({
      method: "evener/goal/updated",
      params: { threadId: model.threadId, ref: "ref_a", goal: pushedGoal },
    });
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(pushedGoal);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.goal).toEqual(pushedGoal);

    resolveSetGoal({ started: true });
    await pending;

    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(pushedGoal);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.goal).toEqual(pushedGoal);
  });

  test("setGoal does not overwrite a newer authoritative hydration", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    let resolveSetGoal: (response: { started: boolean }) => void = () => {
      throw new Error("goal/set handler was not reached");
    };
    const setGoalReachedHandler = nextHandledRequest(
      fake,
      "goal/set",
      () =>
        new Promise((resolve) => {
          resolveSetGoal = resolve;
        }),
    );
    const pending = threadsStore.getState().setGoal("ref_a", "local objective");
    await setGoalReachedHandler;

    const refreshReads: Array<(response: ThreadReadResponse) => void> = [];
    let resolveRefreshReadsReached: () => void = () => {
      throw new Error("both hydration handlers were not reached");
    };
    const refreshReadsReached = new Promise<void>((resolve) => {
      resolveRefreshReadsReached = resolve;
    });
    fake.on(
      "thread/read",
      () =>
        new Promise<ThreadReadResponse>((resolve) => {
          refreshReads.push(resolve);
          if (refreshReads.length === 2) resolveRefreshReadsReached();
        }),
    );
    fake.emitNotification({ method: "evener/thread/resync", params: { threadId: "thr_ref_a", ref: "ref_a" } });
    await refreshReadsReached;

    const hydratedGoal = { objective: "authoritative objective", status: "active" as const, iterations: 6 };
    const authoritativeResponse = readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        goal: hydratedGoal,
      },
    });
    for (const resolveRead of refreshReads) resolveRead(authoritativeResponse);
    await flushUntil(
      () =>
        threadsStore.getState().threads.get("ref_a")?.goal?.objective === hydratedGoal.objective &&
        threadsStore.getState().watchedThreads.get("ref_a")?.goal?.objective === hydratedGoal.objective,
    );
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(hydratedGoal);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.goal).toEqual(hydratedGoal);

    resolveSetGoal({ started: true });
    await pending;

    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(hydratedGoal);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.goal).toEqual(hydratedGoal);
  });

  test("setGoal fallback survives an unaccepted contradictory notification", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    const refreshReads: Array<(response: ThreadReadResponse) => void> = [];
    let resolveRefreshReadsReached: () => void = () => {
      throw new Error("both hydration handlers were not reached");
    };
    const refreshReadsReached = new Promise<void>((resolve) => {
      resolveRefreshReadsReached = resolve;
    });
    fake.on(
      "thread/read",
      () =>
        new Promise<ThreadReadResponse>((resolve) => {
          refreshReads.push(resolve);
          if (refreshReads.length === 2) resolveRefreshReadsReached();
        }),
    );
    fake.emitNotification({ method: "evener/thread/resync", params: { threadId: "thr_ref_a", ref: "ref_a" } });
    await refreshReadsReached;

    let resolveSetGoal: (response: { started: boolean }) => void = () => {
      throw new Error("goal/set handler was not reached");
    };
    const requestReachedHandler = nextHandledRequest(
      fake,
      "goal/set",
      () =>
        new Promise((resolve) => {
          resolveSetGoal = resolve;
        }),
    );

    const pending = threadsStore.getState().setGoal("ref_a", "local objective");
    await requestReachedHandler;
    fake.emitNotification({
      method: "evener/goal/updated",
      params: {
        threadId: "thr_conflicting",
        ref: "ref_a",
        goal: { objective: "contradictory objective", status: "active", iterations: 9 },
      },
    });

    resolveSetGoal({ started: true });
    await pending;

    const fallbackGoal = { objective: "local objective", status: "active", iterations: 0 };
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(fallbackGoal);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.goal).toEqual(fallbackGoal);

    threadsStore.getState().releaseThread("ref_a");
    threadsStore.getState().releaseWatchedThread("ref_a");
    for (const resolveRead of refreshReads) resolveRead(readResponse("ref_a"));
  });

  test("buffered accepted goal notification invalidates a pending response fallback", async () => {
    const fake = connectFakeClient();
    let resolveRead: (response: ThreadReadResponse) => void = () => {
      throw new Error("thread/read handler was not reached");
    };
    const readReachedHandler = nextHandledRequest(
      fake,
      "thread/read",
      () =>
        new Promise<ThreadReadResponse>((resolve) => {
          resolveRead = resolve;
        }),
    );
    const ensuring = threadsStore.getState().ensureThread("ref_a");
    await readReachedHandler;

    let resolveSetGoal: (response: { started: boolean }) => void = () => {
      throw new Error("goal/set handler was not reached");
    };
    const setGoalReachedHandler = nextHandledRequest(
      fake,
      "goal/set",
      () =>
        new Promise((resolve) => {
          resolveSetGoal = resolve;
        }),
    );
    const pending = threadsStore.getState().setGoal("ref_a", "local objective");
    await setGoalReachedHandler;

    const cut = { reached: false };
    resolveRead(markResponseCut(readResponse("ref_a"), cut));
    const pushedGoal = { objective: "buffered pushed objective", status: "active" as const, iterations: 3 };
    await emitAtResponseCut(cut, "ref_a", () =>
      fake.emitNotification({
        method: "evener/goal/updated",
        params: { threadId: "thr_ref_a", ref: "ref_a", goal: pushedGoal },
      }),
    );
    await ensuring;
    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(pushedGoal);

    resolveSetGoal({ started: true });
    await pending;

    expect(threadsStore.getState().threads.get("ref_a")?.goal).toEqual(pushedGoal);
  });

  test("an accepted goal presence change refreshes the tool inventory in tracked and watched threads", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    const goal = { objective: "ship the feature", status: "active" as const, iterations: 0 };
    const refreshed = readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        goal,
        diagnostics: { tools: [{ name: "update_goal", source: "core" }] },
      },
    });
    let reads = 0;
    fake.on("thread/read", () => {
      reads += 1;
      return refreshed;
    });

    fake.emitNotification({
      method: "evener/goal/updated",
      params: { threadId: "thr_ref_a", ref: "ref_a", goal },
    });

    await flushUntil(() => reads >= 2, 50);
    expect(reads).toBe(2);
    await flushUntil(
      () => threadsStore.getState().threads.get("ref_a")?.diagnostics?.tools?.[0]?.name === "update_goal",
      50,
    );
    expect(threadsStore.getState().threads.get("ref_a")?.diagnostics?.tools?.[0]?.name).toBe("update_goal");
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.diagnostics?.tools?.[0]?.name).toBe("update_goal");
  });

  test("an accepted model switch refreshes the tool inventory in tracked and watched threads", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    const refreshed = readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        diagnostics: { tools: [{ name: "edit_file", source: "core" }] },
      },
    });
    let reads = 0;
    fake.on("thread/read", () => {
      reads += 1;
      return refreshed;
    });

    fake.emitNotification({
      method: "thread/model/changed",
      params: { threadId: "thr_ref_a", ref: "ref_a", modelProvider: "openai", model: "gpt-5.2" },
    });

    await flushUntil(() => reads >= 2, 50);
    expect(reads).toBe(2);
    await flushUntil(
      () => threadsStore.getState().threads.get("ref_a")?.diagnostics?.tools?.[0]?.name === "edit_file",
      50,
    );
    expect(threadsStore.getState().threads.get("ref_a")?.diagnostics?.tools?.[0]?.name).toBe("edit_file");
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.diagnostics?.tools?.[0]?.name).toBe("edit_file");
  });

  test("setHumanNote does not overwrite a newer authoritative hydration", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    let resolveSetNote: (response: NotesHumanSetResponse) => void = () => {
      throw new Error("notes/human/set handler was not reached");
    };
    const setNoteReachedHandler = nextHandledRequest(
      fake,
      "notes/human/set",
      () =>
        new Promise((resolve) => {
          resolveSetNote = resolve;
        }),
    );
    const pending = threadsStore.getState().setHumanNote("ref_a", "local note");
    const params = await setNoteReachedHandler;

    const refreshReads: Array<(response: ThreadReadResponse) => void> = [];
    let resolveRefreshReadsReached: () => void = () => {
      throw new Error("both hydration handlers were not reached");
    };
    const refreshReadsReached = new Promise<void>((resolve) => {
      resolveRefreshReadsReached = resolve;
    });
    fake.on(
      "thread/read",
      () =>
        new Promise<ThreadReadResponse>((resolve) => {
          refreshReads.push(resolve);
          if (refreshReads.length === 2) resolveRefreshReadsReached();
        }),
    );
    fake.emitNotification({ method: "evener/thread/resync", params: { threadId: "thr_ref_a", ref: "ref_a" } });
    await refreshReadsReached;

    const authoritativeResponse = readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        humanNote: "authoritative note",
      },
    });
    for (const resolveRead of refreshReads) resolveRead(authoritativeResponse);
    await flushUntil(
      () =>
        threadsStore.getState().threads.get("ref_a")?.humanNote === "authoritative note" &&
        threadsStore.getState().watchedThreads.get("ref_a")?.humanNote === "authoritative note",
    );
    expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("authoritative note");
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.humanNote).toBe("authoritative note");

    resolveSetNote({
      note: "local note",
      receipt: {
        clientMutationId: params.clientMutationId,
        threadId: "thr_ref_a",
        disposition: "applied",
        projectionState: "notProjected",
      },
    });
    await pending;
    await flushPendingTurnsProjectionForTests();
    expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);

    expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("authoritative note");
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.humanNote).toBe("authoritative note");
  });

  test.each(["response", "push", "hydration", "newer draft"] as const)(
    "retry after authoritative absence respects %s authority and the submitted draft generation",
    async (boundary) => {
      const indexedDB = new IDBFactory();
      setMutationStorageForTests(new MutationOutboxIndexedDB({ indexedDB }));
      const fake = connectFakeClient();
      // A mounted draft consumer implies its session pane in production;
      // holding the ref keeps the acknowledged draft from the pane-store
      // eviction sweep this acknowledgment now schedules.
      act(() => {
        workspaceStore.setState({
          panes: [{ id: "p_retry", type: "session", params: { ref: "ref_a" }, slot: "main" }],
          focusedPaneId: "p_retry",
        });
      });
      const snapshot = (humanNote: string) =>
        readResponse("ref_a", {
          evener: { ref: "ref_a", capabilities: CAPABILITIES, humanNote, queue: { revision: 0 } },
        });
      fake.on("thread/read", () => snapshot("A"));
      fake.on("notes/human/set", (params) => ({
        note: params.note ?? "",
        receipt: {
          clientMutationId: params.clientMutationId,
          threadId: "thr_ref_a",
          disposition: "applied",
          projectionState: "notProjected",
        },
      }));
      await threadsStore.getState().ensureThread("ref_a");
      // Response-only control proves this same runtime can acknowledge an ordinary write.
      await threadsStore.getState().setHumanNote("ref_a", "smoke");
      await flushPendingTurnsProjectionForTests();
      expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);
      expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("smoke");
      syncHumanNote("ref_a", "smoke");
      const { result } = renderHook(() => useHumanNoteDraft("ref_a"));
      const firstRequest = nextHandledRequest(fake, "notes/human/set", () => {
        throw new RequestTimeoutError("request lost before acceptance");
      });
      // The draft hook is already mounted: the dispatch, the lost-response
      // settlement, and the outbox persistence all publish to it, so the whole
      // region through the persisted submitted draft is owned.
      const record = await act(async () => {
        const submitted = await threadsStore.getState().setHumanNote("ref_a", "B");
        await firstRequest;
        // vitest's wait: Testing Library's turns the act environment off while
        // it polls, and these publishes would then warn inside this act() (#3928).
        await vi.waitFor(() => expect(result.current?.submitted?.id).toBe(submitted.clientMutationId));
        return submitted;
      });
      expect(result.current?.text).toBe("B");
      const inspector = new MutationOutboxIndexedDB({ indexedDB });
      expect((await inspector.getOutbox(record.clientMutationId))?.payload).toEqual(record.payload);
      fake.on("thread/read", () => snapshot("smoke"));
      const reply = deferred<NotesHumanSetResponse>();
      const retried = nextHandledRequest(fake, "notes/human/set", () => reply.promise);
      // The ready event triggers outbox rediscovery, whose persistence refresh
      // republishes the retained draft to the mounted hook; own the region
      // through the retried request it dispatches.
      const params = await act(async () => {
        fake.emitStateChange("reconnecting");
        fake.emitReady();
        return retried;
      });
      expect(params).toEqual(record.payload);
      expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("smoke");
      if (boundary === "push") {
        act(() =>
          fake.emitNotification({
            method: "evener/notes/updated",
            params: { ref: "ref_a", threadId: "thr_ref_a", humanNote: "new authority" },
          }),
        );
      } else if (boundary === "hydration") {
        fake.on("thread/read", () => snapshot("new authority"));
        act(() =>
          fake.emitNotification({ method: "evener/thread/resync", params: { ref: "ref_a", threadId: "thr_ref_a" } }),
        );
        await waitFor(() => expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("new authority"));
      } else if (boundary === "newer draft") {
        act(() => editHumanNote("ref_a", "C"));
      }
      await act(async () =>
        reply.resolve({
          note: "B",
          receipt: {
            clientMutationId: params.clientMutationId,
            threadId: "thr_ref_a",
            disposition: "applied",
            projectionState: "notProjected",
          },
        }),
      );
      await flushPendingTurnsProjectionForTests();
      expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);
      const authoritative = boundary === "push" || boundary === "hydration" ? "new authority" : "B";
      expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe(authoritative);
      expect(result.current).toMatchObject(
        boundary === "newer draft"
          ? { text: "C", dirty: true, saved: false }
          : { text: authoritative, dirty: false, saved: true },
      );
      expect(await inspector.listOptimistic()).toEqual([]);
      inspector.close();
    },
  );

  test("a rejoin note identity acknowledges canonical text without inventing a chat item", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    fake.on("notes/human/set", () => {
      throw new RequestTimeoutError("lost note response");
    });
    const record = await threadsStore.getState().setHumanNote("ref_a", "raw draft");
    syncHumanNote("ref_a", "A");
    // The mounted draft consumer implies a session pane in production; hold
    // the ref so the acknowledgment's eviction sweep keeps the record.
    act(() => {
      workspaceStore.setState({
        panes: [{ id: "p_rejoin", type: "session", params: { ref: "ref_a" }, slot: "main" }],
        focusedPaneId: "p_rejoin",
      });
    });
    const { result } = renderHook(() => useHumanNoteDraft("ref_a"));
    await waitFor(() => expect(result.current?.submitted?.id).toBe(record.clientMutationId));
    const canonical = " \n\tcanonical\u00a0e\u0301🙂  ";
    fake.on("thread/read", () =>
      readResponse("ref_a", {
        evener: {
          ...readResponse("ref_a").thread.evener,
          humanNote: canonical,
          pendingMutations: [
            {
              clientMutationId: record.clientMutationId,
              method: "notes/human/set",
              executionState: "applied",
              projectionState: "pending",
            },
          ],
        },
        turns: [],
      }),
    );
    act(() => {
      fake.emitStateChange("reconnecting");
      fake.emitReady();
    });
    await waitFor(() => expect(result.current).toMatchObject({ text: canonical, dirty: false, saved: true }));
    await flushPendingTurnsProjectionForTests();
    expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);
    expect((await readMutationPersistence("ref_a")).optimistic).toEqual([]);
    expect(threadsStore.getState().threads.get("ref_a")?.turns).toEqual([]);
  });

  test("a lost note response reconnects with the same independently persisted identity and raw payload", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    const reached = nextHandledRequest(fake, "notes/human/set", () => {
      throw new RequestTimeoutError("lost note response");
    });
    const raw = " \tline one\nline two\u00a0e\u0301🙂  ";
    const record = await threadsStore.getState().setHumanNote("ref_a", raw);
    const first = await reached;
    const independent = new MutationOutboxIndexedDB();
    expect((await independent.getOutbox(record.clientMutationId))?.payload).toEqual(first);
    expect(first.note).toBe(raw);
    const retried = nextHandledRequest(fake, "notes/human/set", (params) => ({
      note: raw,
      receipt: {
        clientMutationId: params.clientMutationId,
        threadId: "thr_ref_a",
        disposition: "replayed",
        projectionState: "notProjected",
      },
    }));
    fake.emitStateChange("reconnecting");
    fake.emitReady();
    expect(await retried).toEqual(first);
    await flushPendingTurnsProjectionForTests();
    expect(await independent.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(await independent.listOptimistic()).toEqual([]);
    independent.close();
  });

  test.each(["ended", "capability"])("blocked notes do not retry after %s loss", async (loss) => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    const storage = new MutationOutboxIndexedDB();
    const record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "notes/human/set",
      payload: { ref: "ref_a", note: "blocked sentinel", expectedInstanceId: "thr_ref_a" },
      attachments: [],
      optimisticDisplay: null,
    });
    await storage.markUnknown(record.clientMutationId, "blockedUnknown");
    const model = threadsStore.getState().threads.get("ref_a");
    if (!model) throw new Error("missing hydrated model");
    threadsStore.setState({
      threads: new Map([
        [
          "ref_a",
          loss === "ended"
            ? { ...model, status: { type: "ended" } }
            : { ...model, capabilities: { ...model.capabilities, sharedNotes: false } },
        ],
      ]),
      mutationAuthorityRefs: new Set(["ref_a"]),
    });
    expect(await retryBlockedMutation(record.clientMutationId)).toBe(false);
    expect(fake.calls.filter((call) => call.method === "notes/human/set")).toEqual([]);
    storage.close();
  });

  test("a urls/updated push arriving during a setHumanNote await does not drop the note commit", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    let resolveSetNote: (response: NotesHumanSetResponse) => void = () => {
      throw new Error("notes/human/set handler was not reached");
    };
    const setNoteReachedHandler = nextHandledRequest(
      fake,
      "notes/human/set",
      () =>
        new Promise((resolve) => {
          resolveSetNote = resolve;
        }),
    );
    const pending = threadsStore.getState().setHumanNote("ref_a", "local note");
    const params = await setNoteReachedHandler;

    // An unrelated urls push carries no note state: it must retire only the
    // urls fallback, leaving the in-flight note commit intact.
    fake.emitNotification({
      method: "evener/urls/updated",
      params: { threadId: "thr_ref_a", ref: "ref_a", urls: [{ id: "u1", url: "https://x.test/y" }] },
    });
    expect(threadsStore.getState().threads.get("ref_a")?.sessionUrls).toEqual([{ id: "u1", url: "https://x.test/y" }]);

    resolveSetNote({
      note: "local note",
      receipt: {
        clientMutationId: params.clientMutationId,
        threadId: "thr_ref_a",
        disposition: "applied",
        projectionState: "notProjected",
      },
    });
    await pending;
    await flushPendingTurnsProjectionForTests();
    expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);

    expect(threadsStore.getState().threads.get("ref_a")?.humanNote).toBe("local note");
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.humanNote).toBe("local note");
  });

  test("rename sends evener/thread/name/set with {ref, name}", async () => {
    const fake = connectFakeClient();
    fake.on("evener/thread/name/set", () => ({}));

    await threadsStore.getState().rename("ref_a", "New title");

    const call = fake.calls.find((c) => c.method === "evener/thread/name/set");
    expect(call?.params).toEqual({ ref: "ref_a", name: "New title" });
  });

  test("compact sends thread/compact/start with {ref}", async () => {
    const fake = connectFakeClient();
    fake.on("thread/compact/start", () => ({}));

    await threadsStore.getState().compact("ref_a");

    const call = fake.calls.find((c) => c.method === "thread/compact/start");
    expect(call?.params).toEqual({ ref: "ref_a" });
  });

  test("shutdown sends thread/shutdown with {ref}", async () => {
    const fake = connectFakeClient();
    fake.on("thread/shutdown", () => ({}));

    await threadsStore.getState().shutdown("ref_a");

    const call = fake.calls.find((c) => c.method === "thread/shutdown");
    expect(call?.params).toEqual({ ref: "ref_a" });
  });

  test("forkFromTurn sends thread/fork with {ref, ...opts} and returns the response verbatim", async () => {
    const fake = connectFakeClient();
    fake.on("thread/fork", () => ({ thread: testThread("ref_child"), originalInput: undefined }));

    const result = await threadsStore
      .getState()
      .forkFromTurn("ref_a", { sourceItemKey: "apptranscript-item-v2:turn_1:0:0", editedInput: "edited text" });

    const call = fake.calls.find((c) => c.method === "thread/fork");
    expect(call?.params).toEqual({
      ref: "ref_a",
      sourceItemKey: "apptranscript-item-v2:turn_1:0:0",
      editedInput: "edited text",
    });
    expect(result.thread.evener.ref).toBe("ref_child");
  });

  test("forkFromTurn supports the aside mode's mutually-exclusive param set", async () => {
    const fake = connectFakeClient();
    fake.on("thread/fork", () => ({ thread: testThread("ref_aside") }));

    await threadsStore.getState().forkFromTurn("ref_a", { aside: true });

    const call = fake.calls.find((c) => c.method === "thread/fork");
    // sourceItemKey carries `omitempty` on the wire (appwire/types_turn.go), so
    // an aside-mode caller that never set it (aside is mutually exclusive
    // with it) sends no field at all.
    expect(call?.params).toEqual({ ref: "ref_a", aside: true });
  });

  test.each<{
    name: string;
    method: MethodName;
    invoke: (state: ReturnType<typeof threadsStore.getState>) => Promise<unknown>;
    response: unknown;
    params: Record<string, unknown>;
    expectedRef?: string;
  }>([
    {
      name: "setModel sends thread/model/set with {ref, modelProvider, model}",
      method: "thread/model/set",
      invoke: (state) => state.setModel("ref_a", "anthropic", "claude-opus-4-1"),
      response: {},
      params: { ref: "ref_a", modelProvider: "anthropic", model: "claude-opus-4-1" },
    },
    {
      name: "setVisionModel sends thread/vision-model/set with {ref, visionModel}",
      method: "thread/vision-model/set",
      invoke: (state) => state.setVisionModel("ref_a", "off"),
      response: {},
      params: { ref: "ref_a", visionModel: "off" },
    },
    {
      name: "setReasoningEffort sends thread/reasoning-effort/set with {ref, reasoningEffort: level}",
      method: "thread/reasoning-effort/set",
      invoke: (state) => state.setReasoningEffort("ref_a", "high"),
      response: {},
      params: { ref: "ref_a", reasoningEffort: "high" },
    },
    {
      name: "rename sends evener/thread/name/set with {ref, name}",
      method: "evener/thread/name/set",
      invoke: (state) => state.rename("ref_a", "New title"),
      response: {},
      params: { ref: "ref_a", name: "New title" },
    },
    {
      name: "compact sends thread/compact/start with {ref}",
      method: "thread/compact/start",
      invoke: (state) => state.compact("ref_a"),
      response: {},
      params: { ref: "ref_a" },
    },
    {
      name: "shutdown sends thread/shutdown with {ref}",
      method: "thread/shutdown",
      invoke: (state) => state.shutdown("ref_a"),
      response: {},
      params: { ref: "ref_a" },
    },
    {
      name: "forkFromTurn sends thread/fork with {ref, ...opts} and returns the response verbatim",
      method: "thread/fork",
      invoke: (state) =>
        state.forkFromTurn("ref_a", {
          sourceItemKey: "apptranscript-item-v2:turn_1:0:0",
          editedInput: "edited text",
        }),
      response: { thread: testThread("ref_child"), originalInput: undefined },
      params: {
        ref: "ref_a",
        sourceItemKey: "apptranscript-item-v2:turn_1:0:0",
        editedInput: "edited text",
      },
      expectedRef: "ref_child",
    },
    {
      // sourceItemKey carries `omitempty` on the wire (appwire/types_turn.go), so
      // an aside-mode caller that never set it (aside is mutually exclusive
      // with it) sends no field at all.
      name: "forkFromTurn supports the aside mode's mutually-exclusive param set",
      method: "thread/fork",
      invoke: (state) => state.forkFromTurn("ref_a", { aside: true }),
      response: { thread: testThread("ref_aside") },
      params: { ref: "ref_a", aside: true },
    },
  ])("$name", async ({ method, invoke, response, params, expectedRef }) => {
    const fake = connectFakeClient();
    answerRequests(fake, method, response);

    const result = await invoke(threadsStore.getState());

    const call = fake.calls.find((c) => c.method === method);
    expect(call?.params).toEqual(params);
    if (expectedRef !== undefined) {
      expect((result as { thread: ReturnType<typeof testThread> }).thread.evener.ref).toBe(expectedRef);
    }
  });

  // The durable clear response is the authoritative replacement snapshot; the
  // dispatcher applies it before settling the outbox record.
  test("clearThread queues thread/clear with the instance fence and applies the response snapshot", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse("ref_a", { turns: [{ id: "turn_1", status: "completed", itemsView: "full", items: [] }] }),
    );
    await threadsStore.getState().ensureThread("ref_a");
    expect(threadsStore.getState().threads.get("ref_a")?.turns).toHaveLength(1);

    fake.on("thread/clear", (params) => clearResponse(params, testThread("ref_a", { turns: [] })));
    await threadsStore.getState().clearThread("ref_a");

    const call = fake.calls.find((c) => c.method === "thread/clear");
    expect(call?.params).toEqual({
      ref: "ref_a",
      expectedInstanceId: "thr_ref_a",
      clientMutationId: expect.any(String),
    });
    expect(threadsStore.getState().threads.get("ref_a")?.turns).toEqual([]);
  });

  test("clearThread updates a watched model tracking the same ref too", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse("ref_a", { turns: [{ id: "turn_1", status: "completed", itemsView: "full", items: [] }] }),
    );
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    fake.on("thread/clear", (params) => clearResponse(params, testThread("ref_a", { turns: [] })));
    await threadsStore.getState().clearThread("ref_a");

    expect(threadsStore.getState().threads.get("ref_a")?.turns).toEqual([]);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.turns).toEqual([]);
  });

  // Dual-map atomicity (round-2 fix): thread/clear's response snapshot lands
  // in threads and watchedThreads through ONE setState (applyClearResponse's
  // single patch), so a synchronous subscriber never sees threads cleared
  // while watchedThreads still holds the old turns.
  test("clearThread replaces both maps in one setState - no synchronous subscriber sees split state", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse("ref_a", { turns: [{ id: "turn_1", status: "completed", itemsView: "full", items: [] }] }),
    );
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().watchThread("ref_a");

    fake.on("thread/clear", (params) => clearResponse(params, testThread("ref_a", { turns: [] })));

    const snapshots: { tracked: number; watched: number }[] = [];
    const unsubscribe = threadsStore.subscribe((state) => {
      snapshots.push({
        tracked: state.threads.get("ref_a")?.turns.length ?? -1,
        watched: state.watchedThreads.get("ref_a")?.turns.length ?? -1,
      });
    });
    try {
      await threadsStore.getState().clearThread("ref_a");
    } finally {
      unsubscribe();
    }

    for (const [i, snap] of snapshots.entries()) {
      expect(snap.tracked, `snapshot ${i} must not be split`).toBe(snap.watched);
    }
    expect(threadsStore.getState().threads.get("ref_a")?.turns).toEqual([]);
    expect(threadsStore.getState().watchedThreads.get("ref_a")?.turns).toEqual([]);
  });

  test("clearThread retains a transport failure for retry and leaves the tracked model untouched", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    fake.on("thread/clear", () => {
      throw new Error("turn in progress");
    });

    const before = threadsStore.getState().threads.get("ref_a");
    await threadsStore.getState().clearThread("ref_a");
    expect(threadsStore.getState().threads.get("ref_a")).toBe(before);
    const persistence = await readMutationPersistence("ref_a");
    expect(persistence.outbox).toHaveLength(1);
    expect(persistence.outbox[0]?.method).toBe("thread/clear");
  });

  // A canceled row's only exits are explicit Retry and the thread going
  // away: when the clear lands, the row leaves with the history it belonged
  // to (docs/design/stop-cancellation-outbox.md §6).
  test("clearThread removes the ref's canceled rows once the clear lands", async () => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await threadsStore.getState().ensureThread("ref_a");
    const canceled = await storage.enqueueIntent({
      targetRef: "ref_a",
      threadId: "thr_ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "stopped before sending" }] },
      attachments: [],
      optimisticDisplay: null,
    });
    await storage.cancelUnattempted("ref_a");

    fake.on("thread/clear", (params) => clearResponse(params, testThread("ref_a", { turns: [] })));
    await threadsStore.getState().clearThread("ref_a");

    await flushPendingTurnsProjectionForTests();
    expect(await storage.getOutbox(canceled.clientMutationId)).toBeUndefined();
  });

  // RoboRev's detached-promise finding: discardCanceledMutations fires the pin
  // refresh without awaiting it, and refreshMutationPins reads storage
  // (listOutbox/listOptimistic) - reads that can reject (a timeout, a
  // VersionError, a retired connection) after the discard already committed.
  // The fired promise must stay inside the discard's best-effort envelope
  // rather than escaping as an unhandled rejection. Reaching the end of this
  // test instead of the runner failing on an unhandled rejection is the
  // assertion, the same rule as the credentials retry test.
  test("a pin-refresh read failing after a successful discard stays best-effort, not an unhandled rejection", async () => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await threadsStore.getState().ensureThread("ref_a");
    const canceled = await storage.enqueueIntent({
      targetRef: "ref_a",
      threadId: "thr_ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "stopped before sending" }] },
      attachments: [],
      optimisticDisplay: null,
    });
    await storage.cancelUnattempted("ref_a");

    // The discard commits; the pin refresh that follows reads storage, and
    // that read fails. The wrapper only arms the failure after the real
    // discard resolves and fires it exactly once - clearThread's own awaited
    // pin refresh that follows must keep the real reads - so the discard
    // itself stays real and only its fired refresh pays the failure.
    const realDiscardCanceled = storage.discardCanceled.bind(storage);
    const realListOptimistic = storage.listOptimistic.bind(storage);
    storage.discardCanceled = (targetRef: string) =>
      realDiscardCanceled(targetRef).then((discarded) => {
        storage.listOptimistic = () => {
          storage.listOptimistic = realListOptimistic;
          return Promise.reject(new Error("pin refresh read failed"));
        };
        return discarded;
      });

    fake.on("thread/clear", (params) => clearResponse(params, testThread("ref_a", { turns: [] })));
    await threadsStore.getState().clearThread("ref_a");

    await flushPendingTurnsProjectionForTests();
    expect(await storage.getOutbox(canceled.clientMutationId)).toBeUndefined();
    // Let a would-be unhandled rejection surface: a few real event-loop turns,
    // each a real storage read the same runtime serves.
    const probe = new MutationOutboxIndexedDB();
    for (let round = 0; round < 5; round += 1) await probe.listOutbox("ref_a");
    probe.close();
    expect(await storage.getOutbox(canceled.clientMutationId)).toBeUndefined();
  });

  // The other half of §6's removal rule: the hub's durable deletion fence is
  // the moment the ref provably no longer exists, so its canceled rows go too.
  test("a hub-deleted thread's canceled rows are removed when the deletion fence lands", async () => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectFakeClient();
    const canceled = await storage.enqueueIntent({
      targetRef: "ref_gone",
      threadId: "thr_ref_gone",
      method: "turn/queue",
      payload: { ref: "ref_gone", input: [{ type: "text", text: "stopped before sending" }] },
      attachments: [],
      optimisticDisplay: null,
    });
    await storage.cancelUnattempted("ref_gone");
    fake.on("thread/read", () => {
      throw new WireError("target has been deleted: local:ref_gone", -32001, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });

    // A deleted ref's ensureThread never settles (its retry loop treats every
    // rejection as transient); the deletion fence, not the promise, is the
    // observable outcome.
    void threadsStore.getState().ensureThread("ref_gone");

    await waitFor(() => {
      expect(threadsStore.getState().deletedRefs.has("ref_gone")).toBe(true);
    });
    await flushPendingTurnsProjectionForTests();
    expect(await storage.getOutbox(canceled.clientMutationId)).toBeUndefined();
  });

  // UI-01: a durable deletion fence is terminal for the ref's hydration
  // lifecycle. A pane retains its claim, but the hub has proven the ref gone,
  // so the retry loop must not keep reading an unrecoverable target and the
  // acquisition promise must settle instead of hanging forever.
  test("a durably deleted ref's hydration is terminal: no retry and a settled acquisition", async () => {
    const fake = connectFakeClient();
    let reads = 0;
    fake.on("thread/read", () => {
      reads += 1;
      throw new WireError("target has been deleted: local:ref_gone", -32001, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });

    const acquisition = threadsStore.getState().ensureThread("local:ref_gone");
    await waitFor(() => {
      expect(threadsStore.getState().deletedRefs.has("local:ref_gone")).toBe(true);
    });
    // The acquisition settles rather than awaiting a retry that can never
    // publish into this owner generation.
    await expect(acquisition).resolves.toBeUndefined();
    expect(reads).toBe(1);
    // Nothing is left to advance: the fence armed no retry.
    expect(scheduledHydrationRetries).toHaveLength(0);
    expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);
  });

  // UI-01's cached-model half: a fence that lands after the ref hydrated must
  // still expose the deletion. The store deliberately keeps the (now stale)
  // model, so the deleted surface has to be read from deletedRefs rather than
  // from "no model".
  test("a deletion fence recorded after hydration exposes the deletion while the cached model remains", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => readResponse("ref_gone", { name: "Soon gone" }));
    await threadsStore.getState().ensureThread("ref_gone");
    expect(threadsStore.getState().threads.has("ref_gone")).toBe(true);

    fake.on("thread/read", () => {
      throw new WireError("target has been deleted: local:ref_gone", -32001, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });
    await expect(threadsStore.getState().refreshThread("ref_gone")).rejects.toThrow(/deleted/);
    await waitFor(() => {
      expect(threadsStore.getState().deletedRefs.has("ref_gone")).toBe(true);
    });
    // The stale model is retained, so the deletion is observable independently
    // of it, and no retry is armed against the unrecoverable target.
    expect(threadsStore.getState().threads.has("ref_gone")).toBe(true);
    expect(scheduledHydrationRetries).toHaveLength(0);
  });

  // Control: the terminal deleted path must not swallow ordinary transient
  // failures - a transport rejection still schedules exactly one retry that
  // recovers the ref.
  test("a transient read failure still schedules one retry and recovers", async () => {
    const fake = connectFakeClient();
    let reads = 0;
    fake.on("thread/read", () => {
      reads += 1;
      if (reads === 1) throw new Error("transport hiccup");
      return readResponse("ref_a", { name: "Recovered" });
    });

    const acquisition = threadsStore.getState().ensureThread("ref_a");
    await waitFor(() => {
      expect(scheduledHydrationRetries).toHaveLength(1);
    });
    expect(threadsStore.getState().deletedRefs.has("ref_a")).toBe(false);

    runScheduledHydrationRetry();
    await expect(acquisition).resolves.toBeUndefined();
    await waitFor(() => {
      expect(threadsStore.getState().threads.has("ref_a")).toBe(true);
    });
    expect(reads).toBe(2);
  });

  // RoboRev on #3010 (Medium): a fence must retire an already-scheduled retry
  // immediately, not leave it to fire. Both hydrate paths call
  // scheduleOwnedHydrationRetry right after recording the fence, and its
  // deleted branch retires the lifecycle - so the timer is cancelled before the
  // rejection even propagates.
  test("a deletion fence cancels an already-scheduled retry immediately and settles the acquisition", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", () => {
      throw new Error("transport hiccup");
    });
    const acquisition = threadsStore.getState().ensureThread("ref_a");
    await waitFor(() => {
      expect(scheduledHydrationRetries).toHaveLength(1);
    });
    expect(scheduledHydrationRetries[0]?.cancelled).toBe(false);

    // The thread is deleted before the retry timer fires: the next read is
    // fenced, and the live retry must be retired there and then.
    fake.on("thread/read", () => {
      throw new WireError("target has been deleted: local:ref_a", -32001, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });
    await expect(threadsStore.getState().refreshThread("ref_a")).rejects.toThrow(/deleted/);

    // No timer advance: the fence retired the lifecycle synchronously.
    expect(scheduledHydrationRetries[0]?.cancelled).toBe(true);
    await expect(acquisition).resolves.toBeUndefined();
    expect(threadsStore.getState().deletedRefs.has("ref_a")).toBe(true);
  });

  // RoboRev on #3010 (Low): the watched (subagent/delegate card) path needs the
  // same terminal coverage as the pane path - a watcher that failed to settle
  // would hang its caller indefinitely.
  test("a durably deleted watched ref's hydration is terminal: no retry and a settled acquisition", async () => {
    const fake = connectFakeClient();
    let reads = 0;
    fake.on("thread/read", () => {
      reads += 1;
      throw new WireError("target has been deleted: local:ref_gone", -32001, {
        evenerErrorInfo: "actionUnavailable",
        mutationOutcome: "targetDeleted",
        retryDisposition: "none",
      });
    });

    const acquisition = threadsStore.getState().watchThread("local:ref_gone");
    await waitFor(() => {
      expect(threadsStore.getState().deletedRefs.has("local:ref_gone")).toBe(true);
    });
    await expect(acquisition).resolves.toBeUndefined();
    expect(reads).toBe(1);
    expect(scheduledHydrationRetries).toHaveLength(0);
    expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);
  });

  // Every direct-request session action reports a wire Conflict as ConflictError.
  const conflictingActions: Array<[string, (state: ReturnType<typeof threadsStore.getState>) => Promise<unknown>]> = [
    ["thread/model/set", (s) => s.setModel("ref_a", "openai", "gpt-5.5")],
    ["thread/reasoning-effort/set", (s) => s.setReasoningEffort("ref_a", "high")],
    ["thread/vision-model/set", (s) => s.setVisionModel("ref_a", "off")],
    ["evener/thread/name/set", (s) => s.rename("ref_a", "New title")],
    ["thread/compact/start", (s) => s.compact("ref_a")],
    ["thread/fork", (s) => s.forkFromTurn("ref_a", { aside: true })],
    ["thread/shutdown", (s) => s.shutdown("ref_a")],
  ];
  test.each(conflictingActions)("%s maps a Conflict rejection to ConflictError", async (method, run) => {
    const fake = connectFakeClient();
    fake.on(method as never, () => {
      throw new WireError("unavailable", -32013, { evenerErrorInfo: "conflict" });
    });

    await expect(run(threadsStore.getState())).rejects.toBeInstanceOf(ConflictError);
  });

  // Issue #195's RCA / PR #211's rejected transport-queuing design: a
  // mutation whose first attempt may already be executing server-side must
  // never blind-retry across a reconnect - it could double-fire a
  // non-idempotent method. Unlike the read-only actions (listJobs and
  // siblings, gated through requireReadyClient), every session action here
  // calls client.request() directly with no ready-wait, so it keeps
  // AppwireClient's synchronous "cannot call ... while reconnecting"
  // rejection. One representative case stands in for the whole family -
  // each wraps the identical direct client.request() call (proven above);
  // repeating this per method would test the same rejection path over and
  // over rather than add real coverage.
  test("setModel rejects synchronously while reconnecting, unlike the read-only actions (representative direct-request mutation)", async () => {
    const fake = connectFakeClient();
    fake.emitStateChange("reconnecting");

    await expect(threadsStore.getState().setModel("ref_a", "openai", "gpt-5.5")).rejects.toThrow(
      /cannot call "thread\/model\/set" while state is "reconnecting"/,
    );
    expect(fake.calls).toHaveLength(0); // never sent - the real client never reaches socket.send() either
  });
});

describe("useThreadsStore.send", () => {
  test("calls turn/start with text and a base64 image attachment (wire InputItem.data/mediaType/name - appwire/types_turn.go)", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore
      .getState()
      .send("ref_a", "hello", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" }]);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [
        { type: "text", text: "hello" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    });
  });

  test("send with no attachments sends text-only input", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore.getState().send("ref_a", "hello");
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [{ type: "text", text: "hello" }],
    });
  });

  // kata 6nmz: a raw "[image N]" marker on the wire misleads small models -
  // haiku read one as a file path and called read_file("[image 1]") instead of
  // looking at the vision block it was sitting next to. The composer keeps the
  // marker as its tile anchor; the wire gets prose.
  test("translates the composer's [image N] markers to prose on the wire (kata 6nmz)", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore
      .getState()
      .send("ref_a", "[image 1]Describe the attached image", [
        { marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" },
      ]);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [
        { type: "text", text: "(attached image 1: pic.png)Describe the attached image" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    });
  });

  // Spec §3.1: the marker rides InputItem.metadata so the daemon can pair
  // "[image N]" with the scratch path it materializes. The outbox's own
  // identity keys (attachmentRefId/contentSha/size) stay client-side.
  test("emits the marker in attachment metadata for daemon pairing but never the client-only identity (spec §3.1)", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore.getState().send("ref_a", "[image 7]look", [
      {
        marker: 7,
        mediaType: "image/png",
        data: "aGVsbG8=",
        name: "pic.png",
        size: 5,
        contentSha: "sha256:abc",
        attachmentRefId: "ref-7",
      },
    ]);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [
        { type: "text", text: "(attached image 7: pic.png)look" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "7" } },
      ],
    });
    const wire = JSON.stringify(params);
    expect(wire).not.toContain("attachmentRefId");
    expect(wire).not.toContain("contentSha");
    expect(wire).not.toContain('"size"');
  });

  test("an unnamed attachment's marker translates without a dangling name separator (kata 6nmz)", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore
      .getState()
      .send("ref_a", "look: [image 1]", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=" }]);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [
        { type: "text", text: "look: (attached image 1)" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", metadata: { marker: "1" } },
      ],
    });
  });

  test("a marker-less text reaches the wire byte-identical, untrimmed (kata 6nmz / floor §1.12)", async () => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore
      .getState()
      .send("ref_a", "  keep\n  every\n  byte  ", [
        { marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" },
      ]);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [
        { type: "text", text: "  keep\n  every\n  byte  " },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    });
  });

  test.each<{
    name: string;
    text: string;
    attachments?: InputAttachment[];
    input: InputItem[];
    forbiddenWireText?: readonly string[];
  }>([
    {
      name: "calls turn/start with text and a base64 image attachment (wire InputItem.data/mediaType/name - appwire/types_turn.go)",
      text: "hello",
      attachments: [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" }],
      input: [
        { type: "text", text: "hello" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    },
    {
      name: "send with no attachments sends text-only input",
      text: "hello",
      input: [{ type: "text", text: "hello" }],
    },
    // kata 6nmz: a raw "[image N]" marker on the wire misleads small models -
    // haiku read one as a file path and called read_file("[image 1]") instead of
    // looking at the vision block it was sitting next to. The composer keeps the
    // marker as its tile anchor; the wire gets prose.
    {
      name: "translates the composer's [image N] markers to prose on the wire (kata 6nmz)",
      text: "[image 1]Describe the attached image",
      attachments: [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" }],
      input: [
        { type: "text", text: "(attached image 1: pic.png)Describe the attached image" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    },
    // Spec §3.1: the marker rides InputItem.metadata so the daemon can pair
    // "[image N]" with the scratch path it materializes. The outbox's own
    // identity keys (attachmentRefId/contentSha/size) stay client-side.
    {
      name: "emits the marker in attachment metadata for daemon pairing but never the client-only identity (spec §3.1)",
      text: "[image 7]look",
      attachments: [
        {
          marker: 7,
          mediaType: "image/png",
          data: "aGVsbG8=",
          name: "pic.png",
          size: 5,
          contentSha: "sha256:abc",
          attachmentRefId: "ref-7",
        },
      ],
      input: [
        { type: "text", text: "(attached image 7: pic.png)look" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "7" } },
      ],
      forbiddenWireText: ["attachmentRefId", "contentSha", '"size"'],
    },
    {
      name: "an unnamed attachment's marker translates without a dangling name separator (kata 6nmz)",
      text: "look: [image 1]",
      attachments: [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=" }],
      input: [
        { type: "text", text: "look: (attached image 1)" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", metadata: { marker: "1" } },
      ],
    },
    {
      name: "a marker-less text reaches the wire byte-identical, untrimmed (kata 6nmz / floor §1.12)",
      text: "  keep\n  every\n  byte  ",
      attachments: [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" }],
      input: [
        { type: "text", text: "  keep\n  every\n  byte  " },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "pic.png", metadata: { marker: "1" } },
      ],
    },
  ])("$name", async ({ text, attachments, input, forbiddenWireText }) => {
    const fake = connectMutationClient();
    const dispatched = nextHandledRequest(fake, "turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore.getState().send("ref_a", text, attachments);
    const params = await dispatched;

    expect(params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input,
    });
    if (forbiddenWireText !== undefined) {
      const wire = JSON.stringify(params);
      for (const needle of forbiddenWireText) expect(wire).not.toContain(needle);
    }
  });

  // A message is durable before any transport, so it waits for the connection.
  // A control judges state this client cannot see while it is away, so it is
  // refused at once and leaves nothing behind to act later.
  test("a control pressed while reconnecting is refused and stores nothing", async () => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await threadsStore.getState().ensureThread("ref_a");
    const before = fake.calls.length;
    fake.emitStateChange("reconnecting");

    await expect(threadsStore.getState().interrupt("ref_a")).rejects.toBeInstanceOf(Error);
    await expect(threadsStore.getState().drainAsSteer("ref_a", "words")).rejects.toBeInstanceOf(Error);
    expect(await storage.listOutbox()).toEqual([]);
    expect(fake.calls).toHaveLength(before);
  });
});

describe("useThreadsStore.steer / queue / interrupt", () => {
  async function ensureActiveTurn(fake: FakeClient, ref: string): Promise<void> {
    fake.on("thread/read", (params) =>
      readResponse((params as { ref: string }).ref, {
        turns: [{ id: "turn_1", status: "inProgress", itemsView: "" }],
        evener: {
          ref: (params as { ref: string }).ref,
          capabilities: CAPABILITIES,
          queue: { revision: 7 },
          activeTurnId: "turn_1",
        },
      }),
    );
    await threadsStore.getState().ensureThread(ref);
  }

  test("steer sends turn/steer with the composer input and no turn id", async () => {
    const fake = connectMutationClient();
    await ensureActiveTurn(fake, "ref_a");
    fake.on("turn/steer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().steer("ref_a", "steer text");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/steer"));

    const call = fake.calls.find((c) => c.method === "turn/steer");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      input: [{ type: "text", text: "steer text" }],
    });
  });

  test("steer includes a base64 image attachment when provided", async () => {
    const fake = connectMutationClient();
    await ensureActiveTurn(fake, "ref_a");
    fake.on("turn/steer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore
      .getState()
      .steer("ref_a", "steer text", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=" }]);
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/steer"));

    const call = fake.calls.find((c) => c.method === "turn/steer");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      input: [
        { type: "text", text: "steer text" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", metadata: { marker: "1" } },
      ],
    });
  });

  // Stop never names a turn, even here, where this client is tracking one.
  // Naming it could only ever make Stop fail -- the id goes stale when a turn
  // rolls over between the click and the request -- and a refused Stop is the
  // failure the button exists to prevent.
  test("interrupt asks for whatever is running even when this client knows the turn id", async () => {
    const fake = connectMutationClient();
    await ensureActiveTurn(fake, "ref_a");
    expect(threadsStore.getState().threads.get("ref_a")?.activeTurnId).toBe("turn_1");
    fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().interrupt("ref_a");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/interrupt"));

    const call = fake.calls.find((c) => c.method === "turn/interrupt");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
    });
  });

  // Same request from the opposite client state: the session is working, so
  // Stop is on screen, but no turn id has reached this client -- a turn the
  // session started for itself, a boundary between two turns of one drain, or a
  // cold client. This is the window a turn-scoped Stop could not address at all,
  // and the request it produces is identical to the one above.
  test("interrupt with no turn id asks the daemon to stop whatever is running", async () => {
    const fake = connectMutationClient();
    fake.on("thread/read", (params) => readResponse((params as { ref: string }).ref, { status: { type: "active" } }));
    await threadsStore.getState().ensureThread("ref_a");
    expect(threadsStore.getState().threads.get("ref_a")?.activeTurnId ?? "").toBe("");
    fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().interrupt("ref_a");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/interrupt"));

    const call = fake.calls.find((c) => c.method === "turn/interrupt");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
    });
  });

  test("queue sends turn/queue with the composer input and no turn id", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().queue("ref_a", "queued text");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));

    const call = fake.calls.find((c) => c.method === "turn/queue");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      input: [{ type: "text", text: "queued text" }],
    });
  });

  test("a queue receipt's confirmed lineage reaches the accepted copy", async () => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/queue", (params) => ({
      receipt: {
        ...mutationReceipt(params.clientMutationId),
        projectionState: "pending",
        queueEntryIds: ["entry_1"],
      },
    }));

    await threadsStore.getState().queue("ref_a", "queued text");
    await flushIndexedDBUntil(async () => {
      const [accepted] = await storage.listOptimistic("ref_a");
      return accepted?.queueEntryIds?.includes("entry_1") === true;
    });

    const [accepted] = await storage.listOptimistic("ref_a");
    expect(accepted?.queueEntryIds).toEqual(["entry_1"]);
    storage.close();
  });

  test("queue includes a base64 image attachment when provided", async () => {
    const fake = connectMutationClient();
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore
      .getState()
      .queue("ref_a", "", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "x.png" }]);
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));

    const call = fake.calls.find((c) => c.method === "turn/queue");
    // queueText allows empty text when attachments are present (parity
    // finding §B: "image-only queue entries are valid") - buildInput's
    // text.trim() guard means an empty string contributes no text item.
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      input: [{ type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "x.png", metadata: { marker: "1" } }],
    });
  });

  test.each<{
    name: string;
    method: "turn/steer" | "turn/interrupt" | "turn/queue";
    prepare?: (fake: FakeClient) => Promise<void>;
    checkClientState?: () => void;
    invoke: (state: ReturnType<typeof threadsStore.getState>) => Promise<void>;
    params: Record<string, unknown>;
  }>([
    {
      name: "steer sends turn/steer with the composer input and no turn id",
      method: "turn/steer",
      prepare: (fake) => ensureActiveTurn(fake, "ref_a"),
      invoke: (state) => state.steer("ref_a", "steer text"),
      params: {
        ref: "ref_a",
        clientMutationId: expect.any(String),
        expectedInstanceId: "thr_ref_a",
        input: [{ type: "text", text: "steer text" }],
      },
    },
    {
      name: "steer includes a base64 image attachment when provided",
      method: "turn/steer",
      prepare: (fake) => ensureActiveTurn(fake, "ref_a"),
      invoke: (state) => state.steer("ref_a", "steer text", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=" }]),
      params: {
        ref: "ref_a",
        clientMutationId: expect.any(String),
        expectedInstanceId: "thr_ref_a",
        input: [
          { type: "text", text: "steer text" },
          { type: "image", mediaType: "image/png", data: "aGVsbG8=", metadata: { marker: "1" } },
        ],
      },
    },
    // Stop never names a turn, even here, where this client is tracking one.
    // Naming it could only ever make Stop fail -- the id goes stale when a turn
    // rolls over between the click and the request -- and a refused Stop is the
    // failure the button exists to prevent.
    {
      name: "interrupt asks for whatever is running even when this client knows the turn id",
      method: "turn/interrupt",
      prepare: (fake) => ensureActiveTurn(fake, "ref_a"),
      checkClientState: () => expect(threadsStore.getState().threads.get("ref_a")?.activeTurnId).toBe("turn_1"),
      invoke: (state) => state.interrupt("ref_a"),
      params: { ref: "ref_a", clientMutationId: expect.any(String), expectedInstanceId: "thr_ref_a" },
    },
    // Same request from the opposite client state: the session is working, so
    // Stop is on screen, but no turn id has reached this client -- a turn the
    // session started for itself, a boundary between two turns of one drain, or a
    // cold client. This is the window a turn-scoped Stop could not address at all,
    // and the request it produces is identical to the one above.
    {
      name: "interrupt with no turn id asks the daemon to stop whatever is running",
      method: "turn/interrupt",
      prepare: async (fake) => {
        fake.on("thread/read", (params) =>
          readResponse((params as { ref: string }).ref, { status: { type: "active" } }),
        );
        await threadsStore.getState().ensureThread("ref_a");
      },
      checkClientState: () => expect(threadsStore.getState().threads.get("ref_a")?.activeTurnId ?? "").toBe(""),
      invoke: (state) => state.interrupt("ref_a"),
      params: { ref: "ref_a", clientMutationId: expect.any(String), expectedInstanceId: "thr_ref_a" },
    },
    {
      name: "queue sends turn/queue with the composer input and no turn id",
      method: "turn/queue",
      prepare: (fake) => ensureActiveMutationTarget(fake, "ref_a"),
      invoke: (state) => state.queue("ref_a", "queued text"),
      params: {
        ref: "ref_a",
        clientMutationId: expect.any(String),
        expectedInstanceId: "thr_ref_a",
        input: [{ type: "text", text: "queued text" }],
      },
    },
    // queueText allows empty text when attachments are present (parity
    // finding §B: "image-only queue entries are valid") - buildInput's
    // text.trim() guard means an empty string contributes no text item.
    {
      name: "queue includes a base64 image attachment when provided",
      method: "turn/queue",
      invoke: (state) =>
        state.queue("ref_a", "", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "x.png" }]),
      params: {
        ref: "ref_a",
        clientMutationId: expect.any(String),
        input: [{ type: "image", mediaType: "image/png", data: "aGVsbG8=", name: "x.png", metadata: { marker: "1" } }],
      },
    },
  ])("$name", async ({ method, prepare, checkClientState, invoke, params }) => {
    const fake = connectMutationClient();
    await prepare?.(fake);
    checkClientState?.();
    fake.on(
      method as never,
      ((requestParams: { clientMutationId: string }) => ({
        receipt: mutationReceipt(requestParams.clientMutationId),
      })) as never,
    );

    await invoke(threadsStore.getState());
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === method));

    const call = fake.calls.find((c) => c.method === method);
    expect(call?.params).toEqual(params);
  });
});

// drainAsSteer (kata 0bq1 Path B): the plan's terse locked-interfaces block
// shows `drainAsSteer(ref)`, but the wire method it calls
// (TurnDrainAsSteerParams, appwire/types_turn.go) carries an optional
// Input the daemon appends before draining ("Input lets clients atomically
// append the current composer payload before the drain"), and the parity
// floor's Path B row requires exactly that ("anything + non-empty queue ...
// turn/drainAsSteer carrying the textarea text/items so the daemon
// appends-then-drains atomically" - parity-m5-composer.md §A). Shipping a
// bare `drainAsSteer(ref)` would silently drop the composer's pending
// text/attachments on every Path-B drain, contradicting both the parity
// floor and the "optimistic pending applies uniformly to
// send/steer/queue/drain" binding constraint (which needs to know WHAT was
// submitted to render a pending chip). This store therefore ships
// `drainAsSteer(ref, text, attachments?)`, mirroring send/steer/queue's own
// shape exactly - flagged in the T1 report as an interpretation, not a
// silent deviation.
describe("useThreadsStore.drainAsSteer", () => {
  test("sends turn/drainAsSteer with the composer's text and attachments as input", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/drainAsSteer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore
      .getState()
      .drainAsSteer("ref_a", "drain text", [{ marker: 1, mediaType: "image/png", data: "aGVsbG8=" }]);
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/drainAsSteer"));

    const call = fake.calls.find((c) => c.method === "turn/drainAsSteer");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      expectedQueueRevision: 7,
      input: [
        { type: "text", text: "drain text" },
        { type: "image", mediaType: "image/png", data: "aGVsbG8=", metadata: { marker: "1" } },
      ],
    });
  });

  test("sends an empty input array when the composer was empty (draining the queue alone)", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/drainAsSteer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().drainAsSteer("ref_a", "");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/drainAsSteer"));

    const call = fake.calls.find((c) => c.method === "turn/drainAsSteer");
    expect(call?.params).toEqual({
      ref: "ref_a",
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      expectedQueueRevision: 7,
      input: [],
    });
  });

  // A drain's own thread/queueChanged push names the client mutation ids it
  // consumed (issue #1704). The frame proves the transition, not that the
  // replacement is visible, so the record survives until an authoritative
  // snapshot shows it is no longer queued, pending, or recorded.
  test("a queueChanged naming consumed ids keeps the record until an authoritative snapshot", async () => {
    const fake = connectMutationClient();
    fake.on("turn/queue", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thr_ref_a", { projectionState: "pending" }),
    }));

    await threadsStore.getState().queue("ref_a", "queued");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));

    const inspector = new MutationOutboxIndexedDB();
    let record: Awaited<ReturnType<typeof inspector.listOptimistic>>[number] | undefined;
    for (let attempt = 0; attempt < 20 && !record; attempt += 1) {
      [record] = await inspector.listOptimistic("ref_a");
    }
    if (!record) throw new Error("queued record never reached the optimistic store");

    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        threadId: "thr_ref_a",
        ref: "ref_a",
        queue: { revision: 8 },
        consumedClientMutationIds: [record.clientMutationId],
      },
    });

    await flushIndexedDBUntil(() => false);
    expect(await inspector.getOptimistic(record.clientMutationId)).toBeDefined();

    fake.on("thread/read", () =>
      readResponse("ref_a", {
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          mutationStateAuthoritative: true,
          queue: { revision: 8 },
        },
        turns: [
          {
            id: "turn_replacement",
            status: "completed",
            itemsView: "full",
            items: [
              {
                id: "item_replacement",
                turnId: "turn_replacement",
                type: "userMessage",
                text: "queued",
                clientMutationId: "replacement",
                version: 1,
              },
            ],
          },
        ],
      }),
    );
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(async () => (await inspector.getOptimistic(record.clientMutationId)) === undefined);

    expect(await inspector.getOptimistic(record.clientMutationId)).toBeUndefined();
    inspector.close();
  });

  test("a consumed queue row requests an authoritative refresh and stays until it resolves", async () => {
    const fake = connectMutationClient();
    fake.on("turn/queue", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thr_ref_a", { projectionState: "pending" }),
    }));
    await threadsStore.getState().queue("ref_a", "queued");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    const inspector = new MutationOutboxIndexedDB();
    let record: Awaited<ReturnType<typeof inspector.listOptimistic>>[number] | undefined;
    for (let attempt = 0; attempt < 20 && !record; attempt += 1) {
      [record] = await inspector.listOptimistic("ref_a");
    }
    if (!record) throw new Error("queued record never reached the optimistic store");

    const read = deferred<ThreadReadResponse>();
    const readsBefore = fake.calls.filter((call) => call.method === "thread/read").length;
    fake.on("thread/read", () => read.promise);
    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        threadId: "thr_ref_a",
        ref: "ref_a",
        queue: { revision: 8 },
        consumedClientMutationIds: [record.clientMutationId],
      },
    });
    await flushUntil(() => fake.calls.filter((call) => call.method === "thread/read").length > readsBefore);
    expect(fake.calls.filter((call) => call.method === "thread/read").length).toBeGreaterThan(readsBefore);
    expect(await inspector.getOptimistic(record.clientMutationId)).toBeDefined();

    read.resolve(
      readResponse("ref_a", {
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          mutationStateAuthoritative: true,
          queue: { revision: 8 },
          pendingMutations: [
            {
              clientMutationId: "replacement",
              method: "turn/promoteQueuedAsSteer",
              executionState: "accepted",
              projectionState: "pending",
              queueEntryIds: ["q1"],
            },
          ],
        },
      }),
    );
    await flushIndexedDBUntil(() => false);
    expect(await inspector.getOptimistic(record.clientMutationId)).toBeDefined();
    inspector.close();
  });

  test("a consumed queue row survives a failed authoritative read", async () => {
    const fake = connectMutationClient();
    fake.on("turn/queue", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thr_ref_a", { projectionState: "pending" }),
    }));
    await threadsStore.getState().queue("ref_a", "queued");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    const inspector = new MutationOutboxIndexedDB();
    let record: Awaited<ReturnType<typeof inspector.listOptimistic>>[number] | undefined;
    for (let attempt = 0; attempt < 20 && !record; attempt += 1) {
      [record] = await inspector.listOptimistic("ref_a");
    }
    if (!record) throw new Error("queued record never reached the optimistic store");

    const notification = {
      method: "thread/queueChanged" as const,
      params: {
        threadId: "thr_ref_a",
        ref: "ref_a",
        queue: { revision: 8 },
        consumedClientMutationIds: [record.clientMutationId],
      },
    };
    fake.emitNotification(notification);
    await flushIndexedDBUntil(() => false);
    expect(await inspector.getOptimistic(record.clientMutationId)).toBeDefined();

    fake.on("thread/read", () => {
      throw new Error("authoritative read failed");
    });
    await expect(threadsStore.getState().refreshThread("ref_a")).rejects.toThrow();
    expect(await inspector.getOptimistic(record.clientMutationId)).toBeDefined();
    inspector.close();
  });

  // A malformed consumedClientMutationIds (anything that is not an array of
  // non-empty strings) must be ignored outright: a string is itself iterable
  // character-by-character, so an unguarded spread would settle a record
  // named by coincidence rather than by the daemon. The fixed id below ("a")
  // is deliberately a substring of the malformed value, so an unguarded
  // spread of "abc" would wrongly retire it.
  test("a malformed consumedClientMutationIds on a queueChanged push is ignored, not iterated", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "a" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    fake.on("turn/queue", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thr_ref_a", { projectionState: "pending" }),
    }));

    await threadsStore.getState().queue("ref_a", "queued");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));

    let record: Awaited<ReturnType<typeof storage.listOptimistic>>[number] | undefined;
    for (let attempt = 0; attempt < 20 && !record; attempt += 1) {
      [record] = await storage.listOptimistic("ref_a");
    }
    if (!record) throw new Error("queued record never reached the optimistic store");
    expect(record.clientMutationId).toBe("a");

    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        threadId: "thr_ref_a",
        ref: "ref_a",
        queue: { revision: 8 },
        consumedClientMutationIds: "abc",
      },
    } as unknown as AnyNotification);
    await settleCallerContinuations();

    expect(await storage.getOptimistic("a")).toBeDefined();
    storage.close();
  });
});

describe("useThreadsStore.promoteQueuedAsSteer / cancelQueued", () => {
  function optimisticInput(record: { optimisticDisplay?: unknown } | undefined): InputItem[] {
    return (record?.optimisticDisplay as { input?: InputItem[] } | undefined)?.input ?? [];
  }

  test("promoteQueuedAsSteer sends turn/promoteQueuedAsSteer with {ref, index, expectedEntryId}", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/promoteQueuedAsSteer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", { text: "queued message" });
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/promoteQueuedAsSteer"));

    const call = fake.calls.find((c) => c.method === "turn/promoteQueuedAsSteer");
    expect(call?.params).toEqual({
      ref: "ref_a",
      index: 1,
      clientMutationId: expect.any(String),
      expectedInstanceId: "thr_ref_a",
      expectedEntryId: "entry_2",
    });
  });

  test("promoteQueuedAsSteer keeps file attachments and local Blobs in the durable row", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-attachments" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    // Hold the dispatch so the promoted row stays readable in the outbox.
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));
    const imageBlob = new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" });
    const fileBlob = new Blob([new Uint8Array([4, 5, 6])], { type: "application/pdf" });

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "queued message",
      files: [{ name: "doc.pdf", mediaType: "application/pdf" }],
      attachments: [
        {
          presentationId: "image-1",
          marker: 1,
          name: "pic.png",
          mediaType: "image/png",
          size: 3,
          contentSha: "sha-image",
          blob: imageBlob,
        },
        {
          presentationId: "file-2",
          marker: 2,
          kind: "file",
          name: "doc.pdf",
          mediaType: "application/pdf",
          size: 3,
          contentSha: "sha-file",
          blob: fileBlob,
        },
      ],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    expect(record?.attachments.map(({ blob: _blob, ...attachment }) => attachment)).toEqual([
      {
        presentationId: "image-1",
        marker: 1,
        kind: "image",
        name: "pic.png",
        mediaType: "image/png",
        size: 3,
        contentSha: "sha-image",
      },
      {
        presentationId: "file-2",
        marker: 2,
        kind: "file",
        name: "doc.pdf",
        mediaType: "application/pdf",
        size: 3,
        contentSha: "sha-file",
      },
    ]);
    const imageBytes = record?.attachments[0]?.blob;
    const fileBytes = record?.attachments[1]?.blob;
    if (!imageBytes || !fileBytes) throw new Error("promoted row lost its Blobs");
    expect(new Uint8Array(await imageBytes.arrayBuffer())).toEqual(new Uint8Array([1, 2, 3]));
    expect(new Uint8Array(await fileBytes.arrayBuffer())).toEqual(new Uint8Array([4, 5, 6]));
    expect((record?.optimisticDisplay as { input?: unknown } | undefined)?.input).toEqual([
      { type: "text", text: "queued message" },
      {
        type: "image",
        mediaType: "image/png",
        name: "pic.png",
        metadata: { marker: "1", attachmentRefId: "image-1", contentSha: "sha-image", size: "3" },
      },
      {
        type: "file",
        mediaType: "application/pdf",
        name: "doc.pdf",
        metadata: { marker: "2", attachmentRefId: "file-2", contentSha: "sha-file", size: "3" },
      },
    ]);
    expect(JSON.stringify(record?.optimisticDisplay)).not.toContain("base64");
  });

  test("promoteQueuedAsSteer keeps a daemon-supplied image preview in the optimistic input", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-preview" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    // Hold the dispatch so the promoted row stays readable in the outbox.
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));
    const preview = "data:image/png;base64,AQID";

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      images: [{ src: preview, name: "queued.png" }],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    // The queue row was staged on another client, so this one holds no outbox
    // Blob to hydrate from: the daemon's preview bytes ride the promoted input.
    expect(record?.attachments).toEqual([]);
    const input =
      (record?.optimisticDisplay as { input?: { type: string; mediaType?: string; data?: string }[] } | undefined)
        ?.input ?? [];
    const image = input.find((item) => item.type === "image");
    expect(image && `data:${image.mediaType};base64,${image.data}`).toBe(preview);
  });

  test("promoteQueuedAsSteer keeps a daemon-supplied file's attachment reference and content hash", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-file-identity" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      files: [
        {
          name: "notes.txt",
          mediaType: "text/plain",
          size: 5,
          marker: 1,
          path: "/scratch/uploads/notes.txt",
          sha: "abc123",
        },
      ],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    expect(record?.attachments).toEqual([]);
    const input = optimisticInput(record);
    expect(input.find((item) => item.type === "file")).toEqual({
      type: "file",
      mediaType: "text/plain",
      name: "notes.txt",
      path: "/scratch/uploads/notes.txt",
      metadata: { marker: "1", size: "5", sha: "abc123" },
    });
  });

  test("promoteQueuedAsSteer keeps a durable file's projected path and content hash", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-durable-file-identity" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));
    const fileBlob = new Blob([new Uint8Array([4, 5, 6])], { type: "text/plain" });

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      files: [
        {
          name: "notes.txt",
          mediaType: "text/plain",
          size: 3,
          marker: 1,
          path: "/scratch/uploads/notes.txt",
          sha: "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470",
        },
      ],
      attachments: [
        {
          presentationId: "file-1",
          marker: 1,
          kind: "file",
          name: "notes.txt",
          mediaType: "text/plain",
          size: 3,
          contentSha: "sha-file",
          blob: fileBlob,
        },
      ],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    const input = optimisticInput(record);
    expect(input.find((item) => item.type === "file")).toEqual({
      type: "file",
      mediaType: "text/plain",
      name: "notes.txt",
      path: "/scratch/uploads/notes.txt",
      metadata: {
        marker: "1",
        attachmentRefId: "file-1",
        contentSha: "sha-file",
        size: "3",
        sha: "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470",
      },
    });
  });

  test("promoteQueuedAsSteer keeps a served preview's attachment identity in the optimistic input", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-served-preview" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    // Hold the dispatch so the promoted row stays readable in the outbox.
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      images: [{ src: "blob:queued-preview", name: "queued.png", attachmentRefId: "image-1", contentSha: "sha-image" }],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    // The queue row's thumbnail came from a served attachment URL this client
    // holds no bytes for. The promoted row names that same attachment, so the
    // projection resolves the preview the queue row already resolved instead
    // of falling back to a bare placeholder.
    const input =
      (
        record?.optimisticDisplay as
          | { input?: { type: string; data?: string; metadata?: Record<string, string> }[] }
          | undefined
      )?.input ?? [];
    const image = input.find((item) => item.type === "image");
    expect(image?.metadata).toEqual({ marker: "1", attachmentRefId: "image-1", contentSha: "sha-image" });
    expect(image?.data).toBeUndefined();
  });

  test("promoteQueuedAsSteer keeps inline bytes and a served preview side by side", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-mixed-preview" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      images: [
        { src: "data:image/png;base64,AQID", name: "inline.png" },
        { src: "blob:served", name: "served.png", attachmentRefId: "image-2", contentSha: "sha-served" },
      ],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    const [record] = await storage.listOutbox("ref_a");
    // Each preview keeps what its own shape carries, in the queue's order: the
    // inline one its bytes, the served one the attachment identity.
    const input =
      (
        record?.optimisticDisplay as
          | { input?: { type: string; name?: string; data?: string; metadata?: Record<string, string> }[] }
          | undefined
      )?.input ?? [];
    expect(input.filter((item) => item.type === "image")).toEqual([
      { type: "image", mediaType: "image/png", name: "inline.png", data: "AQID", metadata: { marker: "1" } },
      {
        type: "image",
        mediaType: "image/png",
        name: "served.png",
        metadata: { marker: "2", attachmentRefId: "image-2", contentSha: "sha-served" },
      },
    ]);
  });

  test("promoteQueuedAsSteer carries a served preview's bytes so the row survives a reload", async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-served-bytes" });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));
    // The refused promotion whose row the user presses Steer now on: its input
    // names the attachment, and the record holds the bytes the queue row's
    // thumbnail was served from. The projection is what seeds the preview
    // cache, exactly as the rendered row does.
    const bytes = new Blob([new Uint8Array([1, 2, 3])], { type: "image/jpeg" });
    const refused: MutationRecoveryRecord = {
      version: 1,
      clientMutationId: "promote-refused",
      targetRef: "ref_a",
      method: "turn/promoteQueuedAsSteer",
      payload: {
        ref: "ref_a",
        input: [
          {
            type: "image",
            mediaType: "image/jpeg",
            name: "queued.png",
            metadata: { marker: "1", attachmentRefId: "image-1" },
          },
        ],
        clientMutationId: "promote-refused",
      },
      attachments: [
        {
          presentationId: "image-1",
          marker: 1,
          name: "queued.png",
          mediaType: "image/jpeg",
          size: bytes.size,
          blob: bytes,
        },
      ],
      optimisticDisplay: {
        method: "turn/promoteQueuedAsSteer",
        input: [
          {
            type: "image",
            mediaType: "image/jpeg",
            name: "queued.png",
            metadata: { marker: "1", attachmentRefId: "image-1" },
          },
        ],
      },
      intentSequence: 0,
      createdAt: 0,
      state: "blockedUnknown",
      recoveryKind: "rejected",
    };
    const [refusedRow] = projectPendingMessages({
      ref: "ref_a",
      outbox: [],
      optimistic: [],
      recovery: [refused],
      model: undefined,
      isOwnMutationRecord: () => true,
      resolveAttachmentPreviewUrl: (candidate) => attachmentPreviewUrls.resolve(candidate),
    });
    if (refusedRow === undefined) throw new Error("the refused promote row was not projected");

    await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
      text: "",
      images: refusedRow.images ?? [],
    });
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

    // The reload: the preview cache starts empty and the refused row's own
    // bytes left with it, so only the bytes the promoted record staged can
    // resolve a thumbnail.
    const [promoted] = await storage.listOutbox("ref_a");
    expect(promoted?.attachments).toHaveLength(1);
    expect(promoted?.attachments[0]?.blob).toEqual(bytes);
    const reloaded = projectPendingMessages({
      ref: "ref_a",
      outbox: promoted === undefined ? [] : [promoted],
      optimistic: [],
      recovery: [],
      model: undefined,
      isOwnMutationRecord: () => true,
      resolveAttachmentPreviewUrl: (candidate) => new AttachmentPreviewUrlCache().resolve(candidate),
    });

    expect(reloaded[0]?.images?.[0]?.name).toBe("queued.png");
    expect(reloaded[0]?.images?.[0]?.src).toMatch(/^blob:/);
  });

  test("cancelQueued durably enqueues turn/cancelQueued with {ref, index, expectedEntryId}", async () => {
    const fake = connectMutationClient();
    fake.on("turn/cancelQueued", (params) => ({
      removedText: "queued message",
      removedImages: 2,
      receipt: mutationReceipt(params.clientMutationId),
    }));

    await threadsStore.getState().cancelQueued("ref_a", 0, "entry_1");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/cancelQueued"));

    const call = fake.calls.find((c) => c.method === "turn/cancelQueued");
    expect(call?.params).toEqual({
      ref: "ref_a",
      index: 0,
      clientMutationId: expect.any(String),
      expectedEntryId: "entry_1",
    });
  });

  test("editQueued gives the message back once the daemon let it go, and hides it until then", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    const answer = deferred<void>();
    fake.on("turn/cancelQueued", async (params) => {
      await answer.promise;
      return { removedText: "queued message", receipt: mutationReceipt(params.clientMutationId) };
    });

    const edited = threadsStore.getState().editQueued("ref_a", 1, "entry_2", { text: "queued message" });
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/cancelQueued"));
    expect((await readMutationPersistence("ref_a")).recovery).toEqual([]);

    answer.resolve();
    const message = await edited;
    expect(message?.composerText).toBe("queued message");
    expect((await readMutationPersistence("ref_a")).recovery).toEqual([message]);
  });

  test("editQueued ends without the message when a Stop holds its request", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    const answer = deferred<void>();
    fake.on("turn/steer", async (params) => {
      await answer.promise;
      return { receipt: mutationReceipt(params.clientMutationId) };
    });
    fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    await threadsStore.getState().steer("ref_a", "first");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/steer"));
    const edited = threadsStore.getState().editQueued("ref_a", 0, "entry_1", { text: "queued message" });
    await flushIndexedDBUntil(async () => (await readMutationPersistence("ref_a")).outbox.length === 2);

    await threadsStore.getState().interrupt("ref_a");

    await expect(edited).resolves.toBeUndefined();
    expect(fake.calls.some((call) => call.method === "turn/cancelQueued")).toBe(false);
    answer.resolve();
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/interrupt"));
  });

  test("editQueued leaves a message that has already begun to the daemon", async () => {
    const fake = connectMutationClient();
    await ensureActiveMutationTarget(fake, "ref_a");
    fake.on("turn/cancelQueued", (params) => {
      throw new WireError("message has already begun", -32013, {
        evenerErrorInfo: "conflict",
        clientMutationId: params.clientMutationId,
        mutationOutcome: "notAccepted",
        retryDisposition: "none",
      });
    });

    await expect(
      threadsStore.getState().editQueued("ref_a", 0, "entry_1", { text: "queued message" }),
    ).resolves.toBeUndefined();
    expect((await readMutationPersistence("ref_a")).recovery.map((record) => record.method)).toEqual([
      "turn/cancelQueued",
    ]);
  });
});

test("promoteQueuedAsSteer keeps an already-translated marker literal in its optimistic input", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "promote-literal" });
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await ensureActiveMutationTarget(fake, "ref_a");
  fake.on("turn/promoteQueuedAsSteer", () => new Promise<never>(() => undefined));
  const text = "keep [image 1] as the text it is";

  await threadsStore.getState().promoteQueuedAsSteer("ref_a", 1, "entry_2", {
    text,
    attachments: [
      {
        presentationId: "image-1",
        marker: 1,
        name: "pic.png",
        mediaType: "image/png",
        size: 3,
        blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
      },
    ],
  });
  await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length > 0);

  const [record] = await storage.listOutbox("ref_a");
  const input = (record?.optimisticDisplay as { input?: { type: string; text?: string }[] } | undefined)?.input;
  expect(input?.[0]).toEqual({ type: "text", text });
  expect(input?.[1]).toMatchObject({ type: "image", metadata: { marker: "1", attachmentRefId: "image-1" } });
});

test.each([true, false])(
  "a journal ask that fails after a reconnect keeps the copy for the next one, authoritative=%s",
  async (authoritative) => {
    const unhandled = vi.fn();
    // The web typecheck carries no Node types; the runner is Node.
    const { process } = globalThis as unknown as {
      process: Record<"on" | "off", (event: "unhandledRejection", listener: () => void) => void>;
    };
    process.on("unhandledRejection", unhandled);
    onTestFinished(() => process.off("unhandledRejection", unhandled));
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
    const outbox = await storage.enqueueIntent({
      targetRef: "ref_a",
      threadId: "thr_ref_a",
      method: "turn/start",
      payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "kept" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "kept" }] },
    });
    await storage.markAttempted(outbox.clientMutationId);
    await storage.settleApplied(outbox.clientMutationId, { retainDisplayCopy: true });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    fake.on("thread/read", () =>
      readResponse("ref_a", {
        evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: {}, mutationStateAuthoritative: authoritative },
      }),
    );
    const initialize = fake.initializeResult;
    if (!initialize) throw new Error("FakeClient has no initialize result");
    fake.scriptHandshake({ ...initialize, features: { ...initialize.features, mutationStatusV1: true } });
    let answers = false;
    fake.on("evener/mutation/status", (params) => {
      if (!answers) throw new RequestTimeoutError("no answer");
      return {
        receipts: params.clientMutationIds.map((id) => ({ ...mutationReceipt(id), projectionState: "reflected" })),
      };
    });
    const asks = () => fake.calls.filter((call) => call.method === "evener/mutation/status").length;
    await threadsStore.getState().ensureThread("ref_a");

    fake.emitStateChange("reconnecting");
    fake.emitStateChange("ready");
    await flushIndexedDBUntil(() => asks() === 1);
    await settleCallerContinuations();
    expect(asks()).toBe(1);
    expect(await storage.getOptimistic("m1")).toBeDefined();

    answers = true;
    fake.emitStateChange("reconnecting");
    fake.emitStateChange("ready");
    await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1")) === undefined);
    expect(await storage.getOptimistic("m1")).toBeUndefined();
    expect(unhandled).not.toHaveBeenCalled();
    storage.close();
  },
);

test("a reconnect asks the journal for a saved session's retained copy", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
  const outbox = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thr_replacement",
    method: "turn/start",
    payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "after clear" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "after clear" }] },
  });
  await storage.markAttempted(outbox.clientMutationId);
  await storage.settleApplied(outbox.clientMutationId, { retainDisplayCopy: true });
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  // A retired replacement answers from its saved journal, which publishes no
  // live mutation authority: the read alone cannot prove the copy was delivered.
  fake.on("thread/read", (params) => {
    const ref = params.ref ?? "ref_a";
    return readResponse(ref, {
      evener: { ref, capabilities: CAPABILITIES, queue: {}, mutationStateAuthoritative: false },
    });
  });
  const initialize = fake.initializeResult;
  if (!initialize) throw new Error("FakeClient has no initialize result");
  fake.scriptHandshake({ ...initialize, features: { ...initialize.features, mutationStatusV1: true } });
  fake.on("evener/mutation/status", (params) => ({
    receipts: params.clientMutationIds.map((id) => ({ ...mutationReceipt(id), projectionState: "reflected" })),
  }));

  await threadsStore.getState().ensureThread("ref_a");
  expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(false);
  expect(await storage.getOptimistic("m1")).toBeDefined();

  fake.emitStateChange("reconnecting");
  fake.emitStateChange("ready");

  await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1")) === undefined);
  expect(await storage.getOptimistic("m1")).toBeUndefined();
  const statusCalls = fake.calls.filter((call) => call.method === "evener/mutation/status");
  expect(statusCalls).toHaveLength(1);
  // The copy names the replacement session, so the ask does too.
  expect(statusCalls[0]?.params).toMatchObject({ ref: "ref_a", threadId: "thr_replacement" });
  // Only the read-only ask ran: the saved read proved no payload replay.
  expect(fake.calls.filter((call) => call.method === "turn/start")).toEqual([]);
  storage.close();
});

describe("a failed replay of an accepted copy", () => {
  // Every attempt to learn the copy's outcome is one status ask. The transcript
  // names no input, so nothing but the connection's own replay asks.
  async function reconnectWithCopy(live: boolean) {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "performance"] });
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
    onTestFinished(() => {
      storage.close();
      vi.useRealTimers();
    });
    await storage.enqueueIntent({
      targetRef: "ref_a",
      threadId: "thr_ref_a",
      method: "turn/start",
      payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "waiting" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "waiting" }] },
    });
    await storage.markAttempted("m1");
    await storage.settleApplied("m1", { retainDisplayCopy: true });
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    const hub = { live, answer: async (): Promise<"pending" | "reflected"> => "reflected" };
    fake.on("thread/read", (params) => {
      const ref = params.ref ?? "ref_a";
      return readResponse(ref, {
        evener: { ref, capabilities: CAPABILITIES, queue: {}, mutationStateAuthoritative: hub.live },
      });
    });
    const initialize = fake.initializeResult;
    if (!initialize) throw new Error("FakeClient has no initialize result");
    fake.scriptHandshake({ ...initialize, features: { ...initialize.features, mutationStatusV1: true } });
    fake.on("evener/mutation/status", async (params) => {
      const projectionState = await hub.answer();
      return { receipts: params.clientMutationIds.map((id) => ({ ...mutationReceipt(id), projectionState })) };
    });
    await threadsStore.getState().ensureThread("ref_a");
    await flushIndexedDBUntil(() => false);
    const asks = () => fake.calls.filter((call) => call.method === "evener/mutation/status").length;
    const reconnect = () => {
      fake.emitStateChange("reconnecting");
      fake.emitStateChange("ready");
    };
    const discover = async () => {
      await vi.advanceTimersByTimeAsync(2_000);
      await flushIndexedDBUntil(() => false);
    };
    const resync = async () => {
      fake.emitNotification({ method: "evener/thread/resync", params: { ref: "ref_a", threadId: "thr_ref_a" } });
      await flushIndexedDBUntil(() => false);
    };
    const settled = async () => (await storage.getOptimistic("m1")) === undefined;
    return { fake, hub, asks, reconnect, discover, resync, settled };
  }
  const refuse = async (): Promise<never> => {
    throw new Error("journal busy");
  };

  test.each([true, false])("is asked again while the connection stays up (live session: %s)", async (authoritative) => {
    const { hub, asks, reconnect, discover, settled } = await reconnectWithCopy(authoritative);
    hub.answer = refuse;
    reconnect();
    await flushIndexedDBUntil(() => asks() > 0);
    await flushIndexedDBUntil(() => false);
    expect(await settled()).toBe(false);

    hub.answer = async () => "reflected";
    await discover();
    expect(await settled()).toBe(true);
  });

  test("is asked again after its session ended", async () => {
    const { fake, hub, asks, reconnect, discover, resync, settled } = await reconnectWithCopy(true);
    hub.answer = refuse;
    reconnect();
    await flushIndexedDBUntil(() => asks() > 0);
    await flushIndexedDBUntil(() => false);
    hub.live = false;
    await resync();
    hub.answer = async () => "reflected";
    await discover();
    expect(await settled()).toBe(true);
    // A saved read proves no payload replay.
    expect(fake.calls.filter((call) => call.method === "turn/start")).toEqual([]);
  });

  test("on a resync is asked again, and an answered one is not repeated at each later resync", async () => {
    const { hub, asks, reconnect, discover, resync } = await reconnectWithCopy(true);
    hub.answer = async () => "pending";
    reconnect();
    await flushIndexedDBUntil(() => asks() > 0);
    await flushIndexedDBUntil(() => false);
    hub.answer = refuse;
    await resync();
    expect(asks()).toBe(2);

    hub.answer = async () => "pending";
    await discover();
    expect(asks()).toBe(3);
    await resync();
    await discover();
    await resync();
    expect(asks()).toBe(3);
  });

  test("is asked at a widening distance while the hub keeps refusing", async () => {
    const { hub, asks, reconnect, discover, settled } = await reconnectWithCopy(true);
    hub.answer = refuse;
    reconnect();
    await flushIndexedDBUntil(() => asks() > 0);
    for (let tick = 0; tick < 60; tick += 1) await discover();
    expect(asks()).toBeGreaterThan(3);
    expect(asks()).toBeLessThan(12);

    hub.answer = async () => "reflected";
    for (let tick = 0; tick < 30; tick += 1) await discover();
    expect(await settled()).toBe(true);
  });

  test("cut off by a dropped connection runs again on the next one", async () => {
    const { fake, hub, asks, reconnect, settled } = await reconnectWithCopy(true);
    let drop: (error: Error) => void = () => {};
    hub.answer = () =>
      new Promise<never>((_, reject) => {
        drop = reject;
      });
    reconnect();
    await flushIndexedDBUntil(() => asks() > 0);
    fake.emitStateChange("reconnecting");
    drop(new Error("connection closed"));
    await flushIndexedDBUntil(() => false);

    hub.answer = async () => "reflected";
    fake.emitStateChange("ready");
    await flushIndexedDBUntil(settled);
    expect(await settled()).toBe(true);
  });
});

// The newest page of a long turn holds only its tool rows: it names no input,
// and neither does the daemon's pending set once the turn has taken the message.
describe("an accepted copy behind a page of tool rows", () => {
  async function openConversation() {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "m1" });
    onTestFinished(() => storage.close());
    setMutationStorageForTests(storage);
    const fake = connectMutationClient();
    const hub = { rows: 0, pending: false, projection: "reflected" as "pending" | "reflected" };
    fake.on("thread/read", (params) => {
      const ref = params.ref ?? "ref_a";
      const items = Array.from({ length: hub.rows }, (_, index) => ({
        id: `tool_${index}`,
        type: "commandExecution" as const,
        turnId: "turn_1",
        position: { entry: index, item: 0 },
        version: 1,
        command: "true",
        status: "completed" as const,
      }));
      return readResponse(ref, {
        turns: hub.rows === 0 ? [] : [{ id: "turn_1", status: "completed", itemsView: "full", items }],
        evener: {
          ref,
          capabilities: CAPABILITIES,
          queue: {},
          mutationStateAuthoritative: true,
          pendingMutations: hub.pending
            ? [{ clientMutationId: "m1", method: "turn/start", executionState: "pending", projectionState: "pending" }]
            : [],
        },
      });
    });
    const initialize = fake.initializeResult;
    if (!initialize) throw new Error("FakeClient has no initialize result");
    fake.scriptHandshake({ ...initialize, features: { ...initialize.features, mutationStatusV1: true } });
    fake.on("evener/mutation/status", (params) => ({
      receipts: params.clientMutationIds.map((id) => ({
        ...mutationReceipt(id),
        projectionState: hub.projection,
      })),
    }));
    fake.on("turn/start", (params) => ({
      turn: { id: "turn_1", status: "inProgress", itemsView: "full", items: [] },
      receipt: { ...mutationReceipt(params.clientMutationId), projectionState: "pending" },
    }));
    const asks = () => fake.calls.filter((call) => call.method === "evener/mutation/status").length;
    const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;
    const resync = async () => {
      const before = reads();
      fake.emitNotification({ method: "evener/thread/resync", params: { ref: "ref_a", threadId: "thr_ref_a" } });
      await flushIndexedDBUntil(() => reads() > before);
      await flushIndexedDBUntil(() => false);
    };
    const reconnect = async () => {
      fake.emitStateChange("reconnecting");
      fake.emitStateChange("ready");
      await flushIndexedDBUntil(() => false);
    };
    const send = async () => {
      await threadsStore.getState().send("ref_a", "hello");
      await flushIndexedDBUntil(async () => (await storage.getOptimistic("m1")) !== undefined);
      expect(await storage.getOptimistic("m1")).toBeDefined();
    };
    const settled = async () => (await storage.getOptimistic("m1")) === undefined;
    return { storage, hub, asks, reconnect, resync, send, settled };
  }

  test.each([0, 40])("is settled by the next read when the conversation opened with %s rows", async (rows) => {
    const { hub, resync, send, settled } = await openConversation();
    hub.rows = rows;
    await threadsStore.getState().ensureThread("ref_a");
    await send();

    hub.rows = 40;
    await resync();
    expect(await settled()).toBe(true);
  });

  test("is settled by the read of a conversation that only the background holds", async () => {
    const { storage, hub, reconnect, settled } = await openConversation();
    await reconnect();
    await storage.enqueueIntent({
      targetRef: "ref_a",
      threadId: "thr_ref_a",
      method: "turn/start",
      payload: { ref: "ref_a", clientMutationId: "m1", input: [{ type: "text", text: "hello" }] },
      attachments: [],
      optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "hello" }] },
    });
    await storage.markAttempted("m1");
    await storage.settleApplied("m1", { retainDisplayCopy: true });
    expect(await settled()).toBe(false);

    hub.rows = 40;
    const background = acquireBackgroundThread("ref_a");
    await background.ready;
    await flushIndexedDBUntil(settled);
    expect(await settled()).toBe(true);
    await background.release();
  });

  test("is asked about once while its outcome stays open, and not while the read lists it", async () => {
    const { hub, asks, resync, send, settled } = await openConversation();
    hub.rows = 40;
    hub.projection = "pending";
    await threadsStore.getState().ensureThread("ref_a");
    await send();
    hub.pending = true;
    await resync();
    expect(asks()).toBe(0);

    hub.pending = false;
    await resync();
    expect(asks()).toBe(1);
    await resync();
    await resync();
    expect(asks()).toBe(1);
    expect(await settled()).toBe(false);
  });
});

// A queue row that left the queue is drawn until its message is on screen. The
// newest page of a long turn does not reach back to the message, so the row
// ends by a read that lists the entry nowhere among the waiting input.
describe("a carried queue row behind a page of tool rows", () => {
  type Overrides = NonNullable<Parameters<typeof readResponse>[1]>;
  const queued = { revision: 1, depth: 1, ids: ["q1"], clientMutationIds: ["m9"], texts: ["queued elsewhere"] };

  function page(rows: number, evener: Partial<Overrides["evener"]> = {}, overrides: Overrides = {}) {
    const items = Array.from({ length: rows }, (_, index) => ({
      id: `tool_${index}`,
      type: "commandExecution" as const,
      turnId: "turn_1",
      position: { entry: index + 1, item: 0 },
      version: 1,
      command: "true",
      status: "completed" as const,
    }));
    return readResponse("ref_a", {
      ...overrides,
      turns: rows === 0 ? [] : [{ id: "turn_1", status: "completed", itemsView: "full", items }],
      evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: {}, mutationStateAuthoritative: true, ...evener },
    });
  }

  async function carryRow() {
    const fake = connectMutationClient();
    const hub = { answer: (): ThreadReadResponse | Promise<ThreadReadResponse> => page(0, { queue: queued }) };
    fake.on("thread/read", () => hub.answer());
    await threadsStore.getState().ensureThread("ref_a");
    const dropFromQueue = () =>
      fake.emitNotification({
        method: "thread/queueChanged",
        params: { threadId: "thr_ref_a", ref: "ref_a", queue: { revision: 2, depth: 0, ids: [] } },
      });
    const carried = () => consumedQueueEntriesFor("ref_a").map((row) => row.entryId);
    const refresh = async () => {
      await threadsStore.getState().refreshThread("ref_a");
      await flushUntil(() => false);
    };
    return { hub, dropFromQueue, carried, refresh };
  }

  test("ends with an authoritative read that lists its entry nowhere", async () => {
    const { hub, dropFromQueue, carried, refresh } = await carryRow();
    hub.answer = () => page(0);
    dropFromQueue();
    await refresh();
    // An empty page proves nothing.
    expect(carried()).toEqual(["q1"]);

    const rows = renderHook(() => usePendingMessages("ref_a"));
    await flushPendingTurnsProjectionForTests();
    expect(rows.result.current).toHaveLength(1);
    hub.answer = () => page(40);
    await act(refresh);
    expect(carried()).toEqual([]);
    expect(rows.result.current).toEqual([]);
  });

  test("ends with a read of only the changed rows", async () => {
    const { hub, dropFromQueue, carried, refresh } = await carryRow();
    hub.answer = () => page(40, { queue: queued });
    await refresh();
    hub.answer = () => ({ ...page(0), deltaOnly: true, changes: {} });
    dropFromQueue();
    await refresh();
    expect(carried()).toEqual([]);
  });

  test.each<[string, () => ThreadReadResponse]>([
    ["still queues it", () => page(40, { queue: { ...queued, revision: 3 } })],
    [
      "lists the input that took it",
      () =>
        page(40, {
          pendingMutations: [
            {
              clientMutationId: "drain",
              method: "turn/drainQueuedAsSteer",
              executionState: "accepted",
              projectionState: "pending",
              queueEntryIds: ["q1"],
            },
          ],
        }),
    ],
    ["has no authority over the input", () => page(40, { mutationStateAuthoritative: false })],
    ["needs a resume", () => page(40, { resumeRequired: true })],
    ["needs a restart", () => page(40, {}, { status: { type: "restartRequired" } })],
    ["is not loaded", () => page(40, {}, { status: { type: "notLoaded" } })],
  ])("stays while the read %s", async (_, answer) => {
    const { hub, dropFromQueue, carried, refresh } = await carryRow();
    hub.answer = answer;
    dropFromQueue();
    await refresh();
    expect(carried()).toEqual(["q1"]);
  });

  // A conversation that only the background holds finishes the read in flight
  // before it reads again, so the older answer is published after the frame.
  test("stays through a read that was asked for before the entry left the queue", async () => {
    const fake = connectMutationClient();
    let answer = (): ThreadReadResponse | Promise<ThreadReadResponse> => page(0, { queue: queued });
    fake.on("thread/read", () => answer());
    const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;
    const background = acquireBackgroundThread("ref_a");
    await background.ready;
    const early = deferred<ThreadReadResponse>();
    const late = deferred<ThreadReadResponse>();
    answer = () => early.promise;
    const before = reads();
    fake.emitNotification({ method: "evener/thread/resync", params: { ref: "ref_a", threadId: "thr_ref_a" } });
    await flushUntil(() => reads() > before);
    answer = () => late.promise;
    fake.emitNotification({
      method: "thread/queueChanged",
      params: { threadId: "thr_ref_a", ref: "ref_a", queue: { revision: 2, depth: 0, ids: [] } },
    });
    early.resolve(page(40));
    await flushUntil(() => reads() > before + 1);
    expect(reads()).toBe(before + 2);
    expect(consumedQueueEntriesFor("ref_a").map((row) => row.entryId)).toEqual(["q1"]);

    late.resolve(page(40));
    await flushUntil(() => consumedQueueEntriesFor("ref_a").length === 0);
    expect(consumedQueueEntriesFor("ref_a")).toEqual([]);
    await background.release();
  });
});
