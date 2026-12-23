// @vitest-environment jsdom

// #4816: how many durable projection reads one queued-message press costs, and
// which of them the press itself needs. The issue's second claim is that the
// action's own refresh and the commit feed's notify-driven refresh both run for
// the same ref, so every Edit or Remove pays two full three-store reads.
//
// The count is taken at `listRecoveryDisplayedAt`, whose only production caller
// is `readMutationPersistence` itself (stores/threads.ts:2836). Every other read
// a press causes - the dispatcher's `nextDispatchable`, the pin refresh, the
// recovery scan behind the edit - goes elsewhere, so this counts projection
// reads and nothing else.

import type { Thread, ThreadReadResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { provenanceChangedNotification } from "@evener/appwire-client/testing/notifications";
import { subagentResumedOpenNotification } from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBDatabase, IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { setMutationClientIdentityForTests } from "../../../../stores/mutationClientIdentity";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import { resetThreadsStoreForTests, setMutationStorageForTests, threadsStore } from "../../../../stores/threads";
import { resetAskDockStoreForTests } from "../askDock/askDockStore";
import {
  editQueuedPendingTurn,
  pendingTurnEntries,
  removeQueuedPendingTurn,
  resetPendingTurnsStoreForTests,
  usePendingMessages,
  usePendingTurnEntries,
} from "./pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./testing/flushPendingTurnsProjection";

function thread(mutationStateAuthoritative = false): Thread {
  return {
    id: "thread_a",
    sessionId: "session_a",
    preview: "",
    ephemeral: false,
    modelProvider: "",
    createdAt: 1,
    updatedAt: 1,
    status: { type: "active" },
    cwd: "",
    cliVersion: "",
    source: "evener",
    evener: {
      ref: "ref_a",
      activeTurnId: "turn_1",
      mutationStateAuthoritative,
      capabilities: {
        send: true,
        steer: true,
        interrupt: true,
        compact: true,
        clear: true,
        forkFromTurn: true,
        shutdown: true,
        changeModel: true,
        changeVisionModel: true,
        queue: true,
        goal: true,
        sharedNotes: true,
        rename: true,
      },
      queue: { revision: 1 },
    },
    turns: [{ id: "turn_1", status: "inProgress", itemsView: "full", items: [] }],
  };
}

async function connect(): Promise<FakeClient> {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (): ThreadReadResponse => ({ thread: thread() }));
  connectionStore.getState().connect(fake);
  await threadsStore.getState().ensureThread("ref_a");
  // Offline on purpose: a connected dispatcher attempts the queued row and
  // marks it `attempted`, and an attempted submitting row is no longer the
  // user's to edit (canEditQueuedMessage). The press measured here is the one a
  // reader makes on a queue that is waiting, so the row must keep that shape.
  fake.emitStateChange("reconnecting");
  return fake;
}

function connectVersioned(authoritative = false): FakeClient {
  const fake = new FakeClient("ready");
  fake.on(
    "thread/read",
    (params): ThreadReadResponse => ({
      thread: params.ref === "ref_b" ? siblingThread("ref_b") : thread(authoritative),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 0 },
      requestGeneration: 1,
    }),
  );
  connectionStore.getState().connect(fake);
  return fake;
}

function siblingThread(ref: string): Thread {
  const base = thread();
  return {
    ...base,
    id: `thread_${ref}`,
    sessionId: `session_${ref}`,
    evener: { ...base.evener!, ref },
  };
}

function countProjectionReads(storage: MutationOutboxIndexedDB): { stop: () => number } {
  let projectionReads = 0;
  const displayed = storage.listRecoveryDisplayedAt.bind(storage);
  const spy = vi.spyOn(storage, "listRecoveryDisplayedAt").mockImplementation(async (targetRef: string) => {
    projectionReads += 1;
    return displayed(targetRef);
  });
  return {
    stop: () => {
      spy.mockRestore();
      return projectionReads;
    },
  };
}

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  setMutationClientIdentityForTests(undefined);
  localStorage.clear();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetAskDockStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

// Stages one real queued row the way the composer's own queue path does.
async function queued(storage: MutationOutboxIndexedDB, text: string) {
  return storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/queue",
    attachments: [],
    composerText: text,
    payload: { input: [{ type: "text", text }] },
    optimisticDisplay: { input: [{ type: "text", text }] },
  });
}

test("one Edit press issues one projection read of its ref, not two (#4816)", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const record = await queued(storage, "queued work");
  await connect();
  await flushPendingTurnsProjectionForTests();

  const count = countProjectionReads(storage);
  const edited = await editQueuedPendingTurn(record.clientMutationId, "ref_a");
  await flushPendingTurnsProjectionForTests();
  const projectionReads = count.stop();

  expect(edited).toBeDefined();
  expect(projectionReads).toBe(1);
});

test("one Remove press issues one projection read of its ref, not two (#4816)", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const record = await queued(storage, "queued work");
  await connect();
  await flushPendingTurnsProjectionForTests();

  const count = countProjectionReads(storage);
  const removed = await removeQueuedPendingTurn(record.clientMutationId, "ref_a");
  await flushPendingTurnsProjectionForTests();
  const projectionReads = count.stop();

  expect(removed).toBe(true);
  expect(projectionReads).toBe(1);
});

// The issue requires the action's awaited completion guarantee to survive: a
// press resolves only once the projection its own refresh published is the
// durable one. Now that the notify-driven refresh is suppressed for the press's
// own ref, the press's read is the ONLY thing that publishes it - so this
// assertion fails if that awaited refresh is dropped, and it fails with the
// projection still showing the row as queued. That is what makes the elision
// load-bearing rather than a silent swap.
test("a press publishes its own read before it resolves", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const record = await queued(storage, "queued work");
  await connect();
  const pending = renderHook(() => usePendingMessages("ref_a"));
  await flushPendingTurnsProjectionForTests();
  const before = pending.result.current.find((entry) => entry.id === record.clientMutationId);
  expect(before?.recoveryKind).toBeUndefined();

  // The act() scope is React's, not the projection's: it carries the hook
  // update a press causes. No flush runs after the await, so whatever the
  // projection shows here is only what the press itself published before
  // resolving.
  let resolved: Awaited<ReturnType<typeof editQueuedPendingTurn>>;
  await act(async () => {
    resolved = await editQueuedPendingTurn(record.clientMutationId, "ref_a");
  });
  expect(resolved).toBeDefined();
  const after = pending.result.current.find((entry) => entry.id === record.clientMutationId);
  expect(after?.recoveryKind).toBe("editing");
});

// The invariant #4816 must not break: a message that was queued and
// acknowledged is delivered exactly once, including when the process dies
// between the acknowledgment and the delivery. Here the death is real for this
// layer - the mutation runtime is torn down and its storage closed, then a
// fresh runtime opens the same IndexedDB - and the assertion is that the row
// the press moved into recovery is still there exactly once, and not still
// queued for delivery.
test("a press that lands before the process dies leaves exactly one recoverable row", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const record = await queued(storage, "queued work");
  await connect();
  await flushPendingTurnsProjectionForTests();

  const edited = await editQueuedPendingTurn(record.clientMutationId, "ref_a");
  expect(edited).toBeDefined();
  await flushPendingTurnsProjectionForTests();

  // Process death: runtime torn down, storage closed, projection reset. Nothing
  // survives in memory to answer the reload from.
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();

  // Reload: a fresh runtime over the same durable IndexedDB.
  const reopened = new MutationOutboxIndexedDB();
  setMutationStorageForTests(reopened);
  await connect();
  await flushPendingTurnsProjectionForTests();

  const recovered = (await reopened.listRecovery("ref_a")).filter(
    (candidate) => candidate.clientMutationId === record.clientMutationId,
  );
  expect(recovered).toHaveLength(1);
  expect(recovered[0]).toMatchObject({ recoveryKind: "editing", composerText: "queued work" });
  // It left the outbox, so no later dispatch can deliver it a second time.
  expect(await reopened.listOutbox("ref_a")).toEqual([]);
  reopened.close();
});

test.each([false, true])(
  "updates without delivery evidence leave pending history and storage untouched (pending row: %s)",
  async (hasPendingRow) => {
    const ref = "ref_a";
    const key = "stream:r1/0:agentMessage";
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const pending = hasPendingRow ? await queued(storage, "pending during the reply") : undefined;
    if (pending) await storage.markUnknown(pending.clientMutationId, "blockedUnknown");
    const fake = connectVersioned();
    await threadsStore.getState().ensureThread(ref);
    await threadsStore.getState().ensureThread("ref_b");
    const recordInput = (turnId: string, clientMutationId: string, length: number) =>
      fake.emitNotification({
        method: "history/updated",
        params: {
          ref,
          threadId: "thread_a",
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length },
          turns: [{ id: turnId, status: "completed", itemsView: "full" }],
          items: [{ id: `input_${turnId}`, type: "userMessage", turnId, clientMutationId, text: "x" }],
        },
      });
    recordInput("turn_0", "prior", 1);
    await flushPendingTurnsProjectionForTests();
    const sibling = threadsStore.getState().threads.get("ref_b");
    expect(sibling).toBeDefined();
    let siblingReads = 0;
    const countedSibling = new Proxy(sibling!, {
      get(target, property, receiver) {
        if (
          property === "askPending" ||
          property === "instanceId" ||
          property === "threadId" ||
          property === "queue" ||
          property === "resumeOnlyFoldable"
        )
          siblingReads += 1;
        return Reflect.get(target, property, receiver);
      },
    });
    threadsStore.setState((state) => ({ threads: new Map(state.threads).set("ref_b", countedSibling) }));
    await flushPendingTurnsProjectionForTests();
    siblingReads = 0;
    fake.emitNotification({
      method: "overlay/upserted",
      params: {
        ref,
        threadId: "thread_a",
        item: {
          key,
          kind: "stream",
          roundId: "r1",
          streamId: "r1/0",
          turnId: "turn_1",
          item: { type: "agentMessage", id: key, turnId: "turn_1", roundId: "r1", text: "", status: "inProgress" },
        },
      },
    });
    await flushPendingTurnsProjectionForTests();
    expect(threadsStore.getState().threads.get(ref)?.overlay?.[key]?.item.text).toBe("");
    const pendingIds = pending ? [pending.clientMutationId] : [];
    expect((await storage.listOutbox(ref)).map((row) => row.clientMutationId)).toEqual(pendingIds);
    expect(pendingTurnEntries(ref).map((row) => row.id)).toEqual(pendingIds);
    const displayedTurn = (id: string) =>
      threadsStore
        .getState()
        .threads.get(ref)
        ?.turns.find((turn) => turn.id === id);
    const old = displayedTurn("turn_0");
    if (!old) throw new Error("missing prior turn");
    const items = old.items;
    let historyReads = 0;
    Object.defineProperty(old, "items", {
      get() {
        historyReads++;
        return items;
      },
    });
    let renders = 0;
    const { result } = renderHook(() => {
      renders++;
      return { entries: usePendingTurnEntries(ref), messages: usePendingMessages(ref) };
    });
    await flushPendingTurnsProjectionForTests();
    expect(historyReads).toBeGreaterThan(0);
    expect(result.current.entries.map((row) => row.id)).toEqual(pendingIds);
    expect(result.current.messages.map((row) => row.id)).toEqual(pendingIds);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const reads = vi.spyOn(storage, "listRecoveryDisplayedAt");
    const tx = vi.spyOn(IDBDatabase.prototype, "transaction");
    const arm = async (streamKey: string, chunks: number) => {
      reads.mockClear();
      tx.mockClear();
      for (let i = 0; i < chunks; i++) {
        act(() => {
          fake.emitNotification({
            method: "overlay/delta",
            params: { ref, threadId: "thread_a", key: streamKey, field: "text", delta: "x" },
          });
          // Each chunk reaches the view so batching cannot hide a history scan.
          vi.advanceTimersByTime(65);
        });
      }
      await flushPendingTurnsProjectionForTests();
      return {
        reads: reads.mock.calls.length,
        transactions: tx.mock.calls.length,
        text: threadsStore.getState().threads.get(ref)?.overlay?.[key]?.item.text,
      };
    };
    const idle = await arm(key, 0);
    const ignored = await arm("stream:absent", 10);
    expect(threadsStore.getState().threads.get(ref)?.overlay?.["stream:absent"]).toBeUndefined();
    historyReads = 0;
    renders = 0;
    const oneChunk = await arm(key, 1);
    const tenChunks = await arm(key, 10);
    const update = subagentResumedOpenNotification();
    if (update.method !== "evener/delegate/updated") throw new Error("Expected a delegate update");
    act(() => fake.emitNotification({ ...update, params: { ...update.params, ref, threadId: "thread_a" } }));
    await flushPendingTurnsProjectionForTests();
    expect(threadsStore.getState().threads.get(ref)?.delegates?.[0]?.delegateId).toBe(
      update.params.delegate.delegateId,
    );
    act(() =>
      fake.emitNotification({ method: "evener/jobs/treeUpdated", params: { threadId: "thread_a", ref, revision: 7 } }),
    );
    await flushPendingTurnsProjectionForTests();
    expect(threadsStore.getState().threads.get(ref)?.jobsTreeRevision).toBe(7);
    act(() => fake.emitNotification(provenanceChangedNotification({ ref, threadId: "thread_a" }, 1)));
    await flushPendingTurnsProjectionForTests();
    expect(threadsStore.getState().threads.get(ref)?.conversationProvenance?.revision).toBe(1);
    expect(reads).not.toHaveBeenCalled();
    expect({ transactions: tx.mock.calls.length, historyReads }).toEqual({ transactions: 0, historyReads: 0 });
    expect(renders).toBe(0);
    expect(displayedTurn("turn_0")).toBe(old);
    expect(displayedTurn("turn_1")?.items.find((item) => item.overlayKey === key)?.text).toBe("x".repeat(11));
    expect(result.current.entries.map((row) => row.id)).toEqual(pendingIds);
    expect(result.current.messages.map((row) => row.id)).toEqual(pendingIds);
    expect(pendingTurnEntries(ref).map((row) => row.id)).toEqual(pendingIds);
    expect(threadsStore.getState().threads.get(ref)?.overlay?.[key]?.item.text).toBe("x".repeat(11));
    expect(siblingReads).toBe(0);
    expect({ idle, ignored, oneChunk, tenChunks }).toEqual({
      idle: { reads: 0, transactions: 0, text: "" },
      ignored: { reads: 0, transactions: 0, text: "" },
      oneChunk: { reads: 0, transactions: 0, text: "x" },
      tenChunks: { reads: 0, transactions: 0, text: "x".repeat(11) },
    });
    if (pending) {
      act(() => recordInput("turn_2", pending.clientMutationId, 2));
      expect(result.current.entries).toEqual([]);
      expect(result.current.messages).toEqual([]);
      await flushPendingTurnsProjectionForTests();
    }
  },
);

test("a fresh acquisition reads the durable projection even when the outbox is empty", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  connectVersioned();

  const reads = vi.spyOn(storage, "listRecoveryDisplayedAt");
  await threadsStore.getState().ensureThread("ref_a");
  await flushPendingTurnsProjectionForTests();

  expect(reads.mock.calls.length).toBeGreaterThanOrEqual(1);
  expect(await storage.listOutbox("ref_a")).toHaveLength(0);
  expect(threadsStore.getState().pendingProjectionLoadedRefs.has("ref_a")).toBe(true);
});

test.each([false, true])(
  "a queue revision refreshes once without a composer (authoritative: %s)",
  async (authoritative) => {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const fake = connectVersioned(authoritative);
    await threadsStore.getState().ensureThread("ref_a");
    await flushPendingTurnsProjectionForTests();
    expect(threadsStore.getState().mutationSnapshotRefs.has("ref_a")).toBe(authoritative);
    const record = await queued(storage, "queued work");
    await storage.markUnknown(record.clientMutationId, "blockedUnknown");

    const reads = vi.spyOn(storage, "listRecoveryDisplayedAt");
    const tx = vi.spyOn(IDBDatabase.prototype, "transaction");
    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        threadId: "thread_a",
        ref: "ref_a",
        queue: {
          revision: 2,
          depth: 1,
          ids: ["q1"],
          clientMutationIds: ["another-client-row"],
          texts: ["other"],
          preview: ["other"],
        },
      },
    });
    await flushPendingTurnsProjectionForTests();

    expect(threadsStore.getState().mutationSnapshotRefs.has("ref_a")).toBe(false);
    expect(threadsStore.getState().threads.get("ref_a")?.queue?.revision).toBe(2);
    expect({ reads: reads.mock.calls.length, transactions: tx.mock.calls.length }).toEqual({
      reads: 1,
      transactions: 5,
    });
    expect(pendingTurnEntries("ref_a").find((entry) => entry.id === record.clientMutationId)).toMatchObject({
      state: "blockedUnknown",
    });
  },
);
