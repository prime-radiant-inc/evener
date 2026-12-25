import { deferred } from "@evener/appwire-client/testing/deferred";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../threadTestUtils";
import "fake-indexeddb/auto";
import "../testing/cloneableBlob";
import { RequestTimeoutError, type ThreadReadResponse, WireError } from "@evener/appwire-client";
import { cleanup, waitFor } from "@testing-library/react";
import { IDBDatabase, IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import {
  refreshPendingTurnsProjection,
  resetPendingTurnsStoreForTests,
} from "../panes/session/composer/queue/pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "../panes/session/composer/queue/testing/flushPendingTurnsProjection";
import { resetSubagentModuleStoreForTests } from "../panes/session/transcript/tools/subagentModuleStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { mayHaveRunInQueue } from "./mutationOutbox";
import { MutationOutboxIndexedDB, MutationStorageError, MutationStorageTimeoutError } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import {
  installHydrationRetrySchedulerForTests,
  readMutationPersistence,
  removeQueuedMutation,
  resetThreadsStoreForTests,
  retryBlockedMutation,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import {
  connectMutationClient,
  ensureActiveMutationTarget,
  flushIndexedDBUntil,
  mutationReceipt,
  nextHandledRequest,
  onTurnStart,
  readResponse,
  settleCallerContinuations,
  timeOutDurableEnqueues,
} from "./threadsSessionActionsTestUtils";

interface ScheduledHydrationRetry {
  attempt: number;
  retry: () => void;
  cancelled: boolean;
}

let scheduledHydrationRetries: ScheduledHydrationRetry[] = [];

let restoreHydrationRetryScheduler: (() => void) | null = null;

let cache: IndexedDBTranscriptCachePort;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  resetSubagentModuleStoreForTests();
  scheduledHydrationRetries = [];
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

test.each(["active", "idle"])("manual retry stays blocked after reload of a saved %s delegate", async (status) => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "saved-manual-retry" });
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
    attachments: [],
    optimisticDisplay: { text: "sentinel" },
  });
  await storage.markUnknown(record.clientMutationId, "blockedUnknown");
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  const saved = readResponse("ref_a", { status: { type: status } });
  saved.thread.evener.mutationStateAuthoritative = false;
  fake.on("thread/read", () => saved);
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await settleCallerContinuations();
  expect(threadsStore.getState().restartBlockingObligations.size).toBe(0);
  expect(await retryBlockedMutation(record.clientMutationId)).toBe(false);
  expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
});

test.each(["active", "idle"].flatMap((status) => [true, false].map((accepted) => ({ status, accepted }))))(
  "periodic discovery resumes authority checks for saved $status delegates, accepted=$accepted",
  async ({ status, accepted }) => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    // Per-case private IndexedDB factory, the same pattern this file uses for
    // its other directly driven storage cases. A fresh factory is its own
    // in-memory database namespace: this test awaits only the FIRST settle
    // call, so its reconciliation tail can still be running when the case ends,
    // and a shared (even uniquely named) database let that tail linger in the
    // worker's factory. A private factory means the tail cannot write into a
    // sibling case's records, a rerun cannot inherit a stale `delegate-periodic`
    // record (whose duplicate `add` would mask the real failure as a
    // ConstraintError), and no database is left behind in the shared global
    // factory that the suite's deleteMutationDatabase() never touches.
    const indexedDB = new IDBFactory();
    const databaseName = `evener-mutation-outbox-periodic-${status}-${accepted}`;
    try {
      // The endpoint's reconcile re-queues through a FRESH row (the old row
      // settles superseded and keeps its key), so the factory must be able
      // to produce a second distinct id; the first keeps the bare name.
      let mintedId = 0;
      const storage = new MutationOutboxIndexedDB({
        indexedDB,
        databaseName,
        createMutationId: () => (++mintedId === 1 ? "delegate-periodic" : `delegate-periodic-${mintedId}`),
      });
      const record = await storage.enqueueIntent({
        targetRef: "ref_a",
        method: "turn/queue",
        payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
        attachments: [],
        optimisticDisplay: { text: "sentinel" },
      });
      await storage.markAttempted(record.clientMutationId);
      // The endpoint's reconcile re-queues through a FRESH row carrying the
      // wire id, so the recovery completes under EITHER half of the pair:
      // the read settles the old row directly (accepted), or the minted
      // row's own receipt settles the whole wire pair (absent). Gate on any
      // successful settlement of the ref's work, not on the old row's key.
      const settled = deferred<void>();
      const settleApplied = storage.settleApplied.bind(storage);
      vi.spyOn(storage, "settleApplied").mockImplementation(async (...args) => {
        const result = await settleApplied(...args);
        if (result) settled.resolve();
        return result;
      });
      const settleReceipt = storage.settleReceipt.bind(storage);
      vi.spyOn(storage, "settleReceipt").mockImplementation(async (...args) => {
        const result = await settleReceipt(...args);
        if (result) settled.resolve();
        return result;
      });
      setMutationStorageForTests(storage);
      const fake = connectFakeClient("connecting");
      let recovered = false;
      fake.on("thread/read", () => {
        const response = readResponse("ref_a", { status: { type: status } });
        response.thread.evener.mutationStateAuthoritative = recovered;
        if (recovered && accepted) response.thread.evener.queue.clientMutationIds = [record.clientMutationId];
        return response;
      });
      fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
      fake.emitReady();
      await threadsStore.getState().ensureThread("ref_a");
      // ensureThread resolves on model publication; refreshThread also waits
      // for durable reconciliation before the single simulated recovery tick.
      await threadsStore.getState().refreshThread("ref_a");
      expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
      recovered = true;
      await vi.advanceTimersByTimeAsync(2000);
      await settled.promise;
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(true);
      expect(await storage.getOutbox(record.clientMutationId)).toBeUndefined();
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(accepted ? 0 : 1);
    } finally {
      vi.useRealTimers();
    }
  },
);

test.each(["daemonRestartRequired", "persistenceUnavailable"])(
  "blocked %s mutation invalidates earlier authority on the same connection",
  async (cause) => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    try {
      const storage = new MutationOutboxIndexedDB({ createMutationId: () => "authority-lost" });
      const blocked = deferred<void>();
      const markUnknown = storage.markUnknown.bind(storage);
      vi.spyOn(storage, "markUnknown").mockImplementation(async (...args) => {
        const result = await markUnknown(...args);
        blocked.resolve();
        return result;
      });
      setMutationStorageForTests(storage);
      const fake = connectFakeClient("connecting");
      const fresh = deferred<ThreadReadResponse>();
      let reads = 0;
      fake.on("thread/read", () => {
        reads++;
        return reads === 1 ? readResponse("ref_a", { status: { type: "idle" } }) : fresh.promise;
      });
      fake.on("turn/queue", (params) => {
        throw new WireError("owner unavailable", -32014, {
          evenerErrorInfo: "mutationOutcome",
          clientMutationId: params.clientMutationId,
          mutationOutcome: "unknown",
          retryDisposition: "blocked",
          cause,
        });
      });
      fake.emitReady();
      await threadsStore.getState().ensureThread("ref_a");
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(true);
      await threadsStore.getState().queue("ref_a", "preserve this message");
      await blocked.promise;
      await settleCallerContinuations();
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(false);
      expect(await retryBlockedMutation("authority-lost")).toBe(false);
      await vi.advanceTimersByTimeAsync(2000);
      await flushIndexedDBUntil(() => reads === 2);
      expect(reads).toBe(2);
      const response = readResponse("ref_a", { status: { type: "restartRequired" } });
      response.thread.evener.mutationStateAuthoritative = false;
      fresh.resolve(response);
      await flushIndexedDBUntil(() => threadsStore.getState().threads.get("ref_a")?.status.type === "restartRequired");
      expect((await storage.getOutbox("authority-lost"))?.state).toBe("blockedUnknown");
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  },
);

test.each([true, false])(
  "discovery reconciles another tab's blocked send with cached authority, accepted=%s",
  async (accepted) => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    // The endpoint's reconcile re-queues through a FRESH row (the old row
    // settles superseded and keeps its key), so the factory must be able to
    // produce a second distinct id; the first keeps the bare name.
    let mintedId = 0;
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => (++mintedId === 1 ? "other-tab-blocked" : `other-tab-blocked-${mintedId}`),
    });
    const otherTab = new MutationOutboxIndexedDB({ createMutationId: () => "other-tab-blocked" });
    const settled = deferred<void>();
    const settleApplied = storage.settleApplied.bind(storage);
    vi.spyOn(storage, "settleApplied").mockImplementation(async (...args) => {
      const result = await settleApplied(...args);
      settled.resolve();
      return result;
    });
    const settleReceipt = storage.settleReceipt.bind(storage);
    vi.spyOn(storage, "settleReceipt").mockImplementation(async (...args) => {
      const result = await settleReceipt(...args);
      settled.resolve();
      return result;
    });
    try {
      setMutationStorageForTests(storage);
      const fake = connectFakeClient("connecting");
      let reads = 0;
      fake.on("thread/read", () => {
        reads++;
        const response = readResponse("ref_a", { status: { type: "idle" } });
        if (reads > 1 && accepted)
          response.thread.evener.queue = { revision: 1, clientMutationIds: ["other-tab-blocked"] };
        return response;
      });
      let sends = 0;
      fake.on("turn/queue", (params) => {
        if (++sends === 1) throw new RequestTimeoutError("response lost");
        return { receipt: mutationReceipt(params.clientMutationId) };
      });
      fake.emitReady();
      await threadsStore.getState().ensureThread("ref_a");
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(true);
      await threadsStore.getState().queue("ref_a", "sentinel");
      await flushIndexedDBUntil(() => sends === 1);
      await settleCallerContinuations();
      await otherTab.markUnknown("other-tab-blocked", "blockedUnknown");
      otherTab.close();
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(true);
      await vi.advanceTimersByTimeAsync(2000);
      await flushIndexedDBUntil(() => reads > 1);
      expect(reads).toBe(2);
      await flushIndexedDBUntil(() => accepted || sends === 2);
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(accepted ? 1 : 2);
      await settled.promise;
      expect(await storage.getOutbox("other-tab-blocked")).toBeUndefined();
    } finally {
      otherTab.close();
      vi.useRealTimers();
    }
  },
);

test.each(["accepted", "absent", "unavailable"])(
  "manual retry refreshes authority after another tab blocks a send: %s",
  async (outcome) => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    // Fresh-row re-queue needs a second distinct id; the first keeps the bare name.
    let mintedId = 0;
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => (++mintedId === 1 ? "manual-other-tab" : `manual-other-tab-${mintedId}`),
    });
    const otherTab = new MutationOutboxIndexedDB();
    const fresh = deferred<ThreadReadResponse>();
    try {
      setMutationStorageForTests(storage);
      const fake = connectFakeClient("connecting");
      let reads = 0;
      fake.on("thread/read", () =>
        ++reads === 1 ? readResponse("ref_a", { status: { type: "idle" } }) : fresh.promise,
      );
      let sends = 0;
      fake.on("turn/queue", (params) => {
        if (++sends === 1) throw new RequestTimeoutError("response lost");
        return { receipt: mutationReceipt(params.clientMutationId) };
      });
      fake.emitReady();
      await threadsStore.getState().ensureThread("ref_a");
      await threadsStore.getState().queue("ref_a", "sentinel");
      await flushIndexedDBUntil(() => sends === 1);
      await settleCallerContinuations();
      await otherTab.markUnknown("manual-other-tab", "blockedUnknown");
      otherTab.close();
      expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(true);
      const retry = retryBlockedMutation("manual-other-tab");
      await flushIndexedDBUntil(() => reads === 2);
      expect(reads).toBe(2);
      expect((await storage.getOutbox("manual-other-tab"))?.state).toBe("blockedUnknown");
      expect(sends).toBe(1);
      expect(await retryBlockedMutation("manual-other-tab")).toBe(false);
      const response = readResponse("ref_a", {
        status: { type: outcome === "unavailable" ? "restartRequired" : "idle" },
      });
      if (outcome === "accepted")
        response.thread.evener.queue = { revision: 1, clientMutationIds: ["manual-other-tab"] };
      if (outcome === "unavailable") response.thread.evener.mutationStateAuthoritative = false;
      fresh.resolve(response);
      // The endpoint's Retry is the one authorization that re-queues
      // delivery-uncertain work: the resync settles the row (accepted) or
      // mints a fresh one (absent), and when the authority refresh is
      // UNAVAILABLE it still mints - the press, not the unavailable read,
      // is the authorization, and the fresh row is fenced at birth and
      // reconciles on its own dispatch.
      expect(await retry).toBe(true);
      if (outcome === "absent") await flushIndexedDBUntil(() => sends === 2);
      expect(sends).toBe(outcome === "absent" ? 2 : 1);
      if (outcome === "unavailable") {
        expect((await storage.getOutbox("manual-other-tab"))?.state).toBe("superseded");
        const rows = await storage.listOutbox("ref_a");
        const freshRow = rows.find((row) => row.clientMutationId !== "manual-other-tab");
        expect(freshRow?.payload.clientMutationId).toBe("manual-other-tab");
      }
    } finally {
      fresh.resolve(readResponse("ref_a", { status: { type: "restartRequired" } }));
      otherTab.close();
      vi.useRealTimers();
    }
  },
);

for (const status of ["active", "idle"]) {
  test(`saved ${status} delegate snapshots do not release uncertain mutations`, async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "delegate-uncertain" });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let snapshot = readResponse("ref_a", { status: { type: "restartRequired" } });
    fake.on("thread/read", (params) => ({ ...snapshot, requestGeneration: params.requestGeneration }));
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    const record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    await storage.markAttempted(record.clientMutationId);
    snapshot = readResponse("ref_a", { status: { type: status } });
    Object.assign(snapshot.thread.evener, { mutationStateAuthoritative: false, kind: "subagent" });
    await threadsStore.getState().refreshThread("ref_a");
    expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(true);
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
    snapshot = readResponse("ref_a", {
      evener: {
        ref: "ref_a",
        capabilities: CAPABILITIES,
        queue: { revision: 1, clientMutationIds: [record.clientMutationId] },
      },
    });
    await threadsStore.getState().refreshThread("ref_a");
    expect(await storage.getOutbox(record.clientMutationId)).toBeUndefined();
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(false);
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
  });
}

// Saved history of a session, as a hub answers for one no daemon runs.
function savedRead(facts: object = { servedFrom: "saved-index" }, resumeRequired = false): ThreadReadResponse {
  const response = { ...readResponse("ref_a", { status: { type: "notLoaded" } }), ...facts };
  Object.assign(response.thread.evener, { mutationStateAuthoritative: false, resumeRequired });
  return response;
}

// The turn that runs when loseStop's Stop is pressed.
const STOPPED_TURN = "turn-stopped";

// The answer of a daemon that runs loseStop's session.
function liveRead(evener: object = { activeTurnId: STOPPED_TURN }, turns: object[] = [], answer: object = {}) {
  const response = readResponse("ref_a", { status: { type: "active" } });
  Object.assign(response.thread, { turns });
  Object.assign(response.thread.evener, evener);
  return { ...response, ...answer } as ThreadReadResponse;
}

// A Stop on an active session gets no answer; every id is minted in order from
// "lost-stop-1". serve() sets what the next reads of the session answer.
async function loseStop(opened = liveRead()) {
  let mintedId = 0;
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => `lost-stop-${++mintedId}` });
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  let snapshot = opened;
  fake.on("thread/read", (params) => ({ ...snapshot, requestGeneration: params.requestGeneration }));
  fake.on("turn/interrupt", () => {
    throw new RequestTimeoutError("no answer");
  });
  onTurnStart(fake);
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await threadsStore.getState().interrupt("ref_a");
  await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/interrupt"));
  const serve = (response: ThreadReadResponse) => {
    snapshot = response;
  };
  const sent = (method: string) => fake.calls.filter((call) => call.method === method).length;
  return { storage, fake, serve, sent };
}

test.each([
  { daemon: "gone", written: "before", facts: { servedFrom: "saved-index" }, settles: true },
  { daemon: "gone", written: "after", facts: { servedFrom: "saved-index" }, settles: true },
  {
    daemon: "unread",
    written: "after",
    facts: { servedFrom: "saved-index", fallbackReason: "live-read-failed" },
    settles: false,
  },
  { daemon: "unknown to an older hub", written: "after", facts: {}, settles: false },
])(
  "a Stop with no answer lets a message written $written the read go only once its daemon is gone: $daemon",
  async ({ written, facts, settles }) => {
    const { storage, serve, sent } = await loseStop();
    if (written === "before") await threadsStore.getState().send("ref_a", "next");
    serve(savedRead(facts));
    await threadsStore.getState().refreshThread("ref_a");
    if (written === "after") await threadsStore.getState().send("ref_a", "next");
    // A fixed pump: the refusing cases must show that nothing goes out, and no
    // reconciliation may outlive the case.
    await flushIndexedDBUntil(() => false, 60);
    expect((await storage.getOutbox("lost-stop-1"))?.state).toBe(settles ? undefined : "blockedUnknown");
    expect(sent("turn/start")).toBe(settles ? 1 : 0);
    expect(sent("turn/interrupt")).toBe(1);
  },
);

test("a Stop with no answer that holds no message ends the turn its session runs again", async () => {
  const { storage, fake, serve, sent } = await loseStop();
  serve(savedRead());
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect((await storage.getOutbox("lost-stop-1"))?.state).toBe("blockedUnknown");
  expect(sent("turn/interrupt")).toBe(1);

  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  serve(liveRead());
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => sent("turn/interrupt") === 2);
  await flushIndexedDBUntil(() => false, 60);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

test.each([
  { turn: "still runs", live: liveRead(), goes: true },
  {
    turn: "is unfinished and about to run again",
    live: liveRead({}, [{ id: STOPPED_TURN, items: [], status: "inProgress" }]),
    goes: true,
  },
  { turn: "ended before another one began", live: liveRead({ activeTurnId: "turn-later" }), goes: false },
  { turn: "ended", live: liveRead({}, [{ id: STOPPED_TURN, items: [], status: "completed" }]), goes: false },
])("a Stop with no answer goes again only while the turn it was pressed against can run: it $turn", async (test) => {
  const { storage, fake, serve, sent } = await loseStop();
  serve(savedRead());
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);

  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  serve(test.live);
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
  expect(sent("turn/interrupt")).toBe(test.goes ? 2 : 1);
});

test.each([
  { read: "a daemon that runs its session", response: liveRead() },
  { read: "a hub that runs no daemon for it", response: savedRead() },
])("a Stop with no answer is over at the next read when the page does not know its turn: $read", async (test) => {
  const { storage, fake, serve, sent } = await loseStop(liveRead({}));
  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  serve(test.response);
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
  expect(sent("turn/interrupt")).toBe(1);
});

test("a Stop goes out for its turn alone, however often its answer is lost", async () => {
  const { storage, serve, sent } = await loseStop();
  for (const times of [2, 3]) {
    // The daemon goes each time, so a new copy of the Stop waits for the next.
    serve(savedRead());
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => false, 60);
    serve(liveRead());
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => sent("turn/interrupt") === times);
    await flushIndexedDBUntil(() => false, 60);
    expect(sent("turn/interrupt")).toBe(times);
  }
  serve(liveRead({ activeTurnId: "turn-later" }));
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect(sent("turn/interrupt")).toBe(3);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

// The ids under which the session knows the Stops sent so far.
const sentStops = (fake: ReturnType<typeof connectFakeClient>) =>
  fake.calls
    .filter((call) => call.method === "turn/interrupt")
    .map((call) => (call.params as { clientMutationId: string }).clientMutationId);

test.each([
  { knew: "no turn", opened: liveRead({}) },
  { knew: "a turn that is over", opened: liveRead() },
])("Retry sends a Stop with no answer to the turn that runs then, when the page knew $knew", async ({ opened }) => {
  const { storage, fake, serve } = await loseStop(opened);
  await storage.markUnknown("lost-stop-1", "blockedUnknown");
  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  serve(liveRead({ activeTurnId: "turn-later" }));
  expect(await retryBlockedMutation("lost-stop-1")).toBe(true);
  await flushIndexedDBUntil(() => false, 60);
  expect(sentStops(fake)).toEqual(["lost-stop-1", "lost-stop-1"]);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

test.each([
  { runs: "the turn that ran at the Retry", next: liveRead({ activeTurnId: "turn-later" }), goes: true },
  { runs: "another turn", next: liveRead({ activeTurnId: "turn-last" }), goes: false },
])("a Stop pressed again whose answer is lost too goes out again only for $runs", async ({ next, goes }) => {
  const { storage, fake, serve } = await loseStop(liveRead({}));
  await storage.markUnknown("lost-stop-1", "blockedUnknown");
  threadsStore.setState(({ threads }) => ({
    threads: new Map(threads).set("ref_a", { ...threads.get("ref_a")!, runningTurnId: "turn-later" }),
  }));
  serve(liveRead({ activeTurnId: "turn-later" }));
  await retryBlockedMutation("lost-stop-1");
  await flushIndexedDBUntil(() => sentStops(fake).length === 2);
  await flushIndexedDBUntil(() => false, 60);

  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  serve(next);
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect(sentStops(fake)).toHaveLength(goes ? 3 : 2);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

test.each([
  { knows: "the turn", opened: liveRead(), kept: ["blockedUnknown"] },
  { knows: "no turn", opened: liveRead({}), kept: [] },
])("Retry of a Stop starts no daemon when the page knows $knows", async ({ opened, kept }) => {
  const { storage, fake, serve } = await loseStop(opened);
  await storage.markUnknown("lost-stop-1", "blockedUnknown");
  serve(savedRead());
  await retryBlockedMutation("lost-stop-1");
  await flushIndexedDBUntil(() => false, 60);
  expect(sentStops(fake)).toEqual(["lost-stop-1"]);
  const waiting = (await storage.listOutbox("ref_a")).filter((record) => record.state !== "superseded");
  expect(waiting.map((record) => record.state)).toEqual(kept);
});

// The messages sent so far, by the id their session knows and in order.
const sentMessages = (fake: ReturnType<typeof connectFakeClient>) =>
  fake.calls
    .filter((call) => call.method === "turn/start" || call.method === "turn/queue")
    .map((call) => (call.params as { clientMutationId: string }).clientMutationId);

// A message whose answer is lost, in a session read as `saved` from then on.
async function loseAnswer(saved: ThreadReadResponse, opened = readResponse("ref_a", { status: { type: "idle" } })) {
  let mintedId = 0;
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => `lost-answer-${++mintedId}` });
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  let snapshot = opened;
  fake.on("thread/read", () => snapshot);
  fake.on("turn/start", () => {
    throw new RequestTimeoutError("no answer");
  });
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await threadsStore.getState().send("ref_a", "sent");
  await flushIndexedDBUntil(() => sentMessages(fake).length === 1);
  onTurnStart(fake);
  fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  snapshot = saved;
  return { storage, fake };
}

test.each([
  { read: "at the first read", parked: false },
  { read: "after a read that could not tell", parked: true },
])("with no daemon, a message with no answer goes again under its id before later ones, $read", async ({ parked }) => {
  const mayRun = { servedFrom: "saved-index", fallbackReason: "live-read-failed" };
  const { storage, fake } = await loseAnswer(savedRead(parked ? mayRun : undefined));
  if (parked) {
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a"))[0]?.state === "blockedUnknown");
    fake.on("thread/read", () => savedRead());
  }
  const next = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "next" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "next" }] },
  });

  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => sentMessages(fake).length === 3);
  expect(sentMessages(fake)).toEqual(["lost-answer-1", "lost-answer-1", next.clientMutationId]);
  await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length === 0);
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

test.each([
  {
    reason: "its daemon may still run",
    saved: savedRead({ servedFrom: "saved-index", fallbackReason: "live-read-failed" }),
  },
  { reason: "an older hub does not say", saved: savedRead({}) },
  { reason: "its session waits to be resumed", saved: savedRead({ servedFrom: "saved-index" }, true) },
])("a message with no answer stays uncertain while $reason", async ({ saved }) => {
  const { storage, fake } = await loseAnswer(saved);
  await threadsStore.getState().refreshThread("ref_a");
  // A fixed pump: nothing may go out, and no reconciliation may outlive the case.
  await flushIndexedDBUntil(() => false, 60);
  expect((await storage.listOutbox("ref_a")).map((record) => record.state)).toEqual(["blockedUnknown"]);
  expect(sentMessages(fake)).toEqual(["lost-answer-1"]);
});

test.each(["Stop", "Remove"])("a message with no answer never goes again after a %s", async (press) => {
  const { storage, fake } = await loseAnswer(
    savedRead({ servedFrom: "saved-index", fallbackReason: "live-read-failed" }),
  );
  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a"))[0]?.state === "blockedUnknown");
  if (press === "Stop") await threadsStore.getState().interrupt("ref_a");
  else expect(await removeQueuedMutation("lost-answer-1", "ref_a")).toBe(true);

  fake.on("thread/read", () => savedRead());
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => false, 60);
  expect(sentMessages(fake)).toEqual(["lost-answer-1"]);
});

// An edit of a waiting message gets no answer from the daemon that ran ref_a.
async function loseEditAnswer() {
  setMutationStorageForTests(new MutationOutboxIndexedDB());
  const fake = connectFakeClient("connecting");
  let snapshot = readResponse("ref_a", { status: { type: "active" } });
  fake.on("thread/read", (params) => ({ ...snapshot, requestGeneration: params.requestGeneration }));
  fake.on("turn/cancelQueued", () => {
    throw new RequestTimeoutError("no answer");
  });
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  const asked = () =>
    fake.calls
      .filter((call) => call.method === "turn/cancelQueued")
      .map((call) => (call.params as { clientMutationId: string }).clientMutationId);
  const edited = threadsStore.getState().editQueued("ref_a", 0, "entry_1", { text: "queued message" });
  await flushIndexedDBUntil(() => asked().length === 1);
  const read = async (response: ThreadReadResponse) => {
    snapshot = response;
    await threadsStore.getState().refreshThread("ref_a");
  };
  return { fake, asked, edited, read };
}

// The hub's own answer for a session that no daemon runs.
const refuseWithoutDaemon = (params: { clientMutationId: string }): never => {
  throw new WireError("thread not found", -32011, {
    evenerErrorInfo: "sessionUnavailable",
    clientMutationId: params.clientMutationId,
    mutationOutcome: "notAccepted",
    retryDisposition: "none",
  });
};

test.each(["nothing can tell whether the message still waits", "the hub refuses it for want of a daemon"])(
  "an edit with no answer offers no text while %s",
  async (reason) => {
    const { fake, asked, edited, read } = await loseEditAnswer();
    const saved = savedRead();
    if (reason === "the hub refuses it for want of a daemon") fake.on("turn/cancelQueued", refuseWithoutDaemon);
    else Object.assign(saved.thread.evener, { waitingInputUnknown: true });
    await read(saved);
    await flushIndexedDBUntil(() => asked().length === 2);
    await flushIndexedDBUntil(() => false, 60);
    expect((await readMutationPersistence("ref_a")).recovery).toEqual([]);

    // The daemon that a later request started knows whose the message is.
    fake.on("turn/cancelQueued", (params) => ({
      removedText: "queued message",
      receipt: mutationReceipt(params.clientMutationId),
    }));
    await read(readResponse("ref_a", { status: { type: "active" } }));
    expect((await edited)?.composerText).toBe("queued message");
    expect(new Set(asked()).size).toBe(1);
  },
);

test("an open edit does not keep a later message from starting a daemon", async () => {
  const { fake, asked, read } = await loseEditAnswer();
  fake.on("turn/cancelQueued", refuseWithoutDaemon);
  onTurnStart(fake);
  await read(savedRead());
  await flushIndexedDBUntil(() => asked().length === 2);

  await threadsStore.getState().send("ref_a", "later");
  await flushIndexedDBUntil(() => sentMessages(fake).length === 1);
  expect(sentMessages(fake)).toHaveLength(1);
});

test("a Stop does not end an open edit", async () => {
  const { fake, asked, edited, read } = await loseEditAnswer();
  fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  await threadsStore.getState().interrupt("ref_a");
  await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/interrupt"));
  fake.on("turn/cancelQueued", (params) => ({
    removedText: "queued message",
    receipt: mutationReceipt(params.clientMutationId),
  }));

  await read(readResponse("ref_a", { status: { type: "active" } }));

  expect((await edited)?.composerText).toBe("queued message");
  expect(new Set(asked()).size).toBe(1);
});

test("the message of an open edit may have run once another conversation replaced the one it was made in", async () => {
  const { fake, asked, edited, read } = await loseEditAnswer();
  fake.on("turn/cancelQueued", refuseWithoutDaemon);
  await read(savedRead());
  await flushIndexedDBUntil(() => asked().length === 2);

  const replacement = readResponse("ref_a", { status: { type: "active" } });
  replacement.thread.id = "thr_replacement";
  Object.assign(replacement.thread.evener, { threadId: "thr_replacement", instanceId: "thr_replacement" });
  await flushIndexedDBUntil(() => false, 60);
  await read(replacement);
  expect(await edited).toBeUndefined();
  const { outbox, recovery } = await readMutationPersistence("ref_a");
  expect(outbox).toEqual([]);
  expect(recovery.map((record) => [record.composerText, mayHaveRunInQueue(record)])).toEqual([
    ["queued message", true],
  ]);
});

test("a Stop with no answer holds the message with no answer before it, once no daemon runs their session", async () => {
  const { storage, fake } = await loseAnswer(savedRead(), liveRead());
  fake.on("turn/interrupt", () => {
    throw new RequestTimeoutError("no answer");
  });
  const stopsSent = () => fake.calls.filter((call) => call.method === "turn/interrupt").length;
  await threadsStore.getState().interrupt("ref_a");
  await threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => stopsSent() === 1);
  for (let read = 0; read < 2; read++) {
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => false, 60);
  }
  expect(sentMessages(fake)).toEqual(["lost-answer-1"]);
  expect(stopsSent()).toBe(1);
  expect((await storage.listOutbox("ref_a")).map(({ method, state }) => ({ method, state }))).toEqual([
    { method: "turn/start", state: "blockedUnknown" },
    { method: "turn/interrupt", state: "blockedUnknown" },
  ]);
});

test("a Stop with no answer causes no reads by itself once no daemon runs its session", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "performance"] });
  try {
    const { storage, fake, serve, sent } = await loseStop();
    const scan = async (times: number) => {
      for (let i = 0; i < times; i++) {
        await vi.advanceTimersByTimeAsync(2000);
        await flushPendingTurnsProjectionForTests();
      }
    };
    serve(savedRead());
    await threadsStore.getState().refreshThread("ref_a");
    await scan(5);
    const reads = sent("thread/read");
    await scan(150);
    expect(sent("thread/read")).toBe(reads);
    expect(sent("turn/interrupt")).toBe(1);

    // While the hub cannot say so, a daemon may be running the turn.
    serve(savedRead({ servedFrom: "saved-index", fallbackReason: "live-read-failed" }));
    await threadsStore.getState().refreshThread("ref_a");
    fake.on("turn/interrupt", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    serve(liveRead());
    await scan(60);
    expect(sent("turn/interrupt")).toBe(2);
    expect(await storage.listOutbox("ref_a")).toEqual([]);
  } finally {
    vi.useRealTimers();
  }
});

test("a message no daemon answers goes again after growing pauses", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "performance"] });
  try {
    const { storage, fake } = await loseAnswer(savedRead());
    const sentAt: number[] = [];
    fake.on("turn/start", (params) => {
      sentAt.push(performance.now());
      throw new WireError("the daemon ended", -32000, {
        clientMutationId: params.clientMutationId,
        mutationOutcome: "unknown",
        retryDisposition: "blocked",
      });
    });
    const scan = async (times: number) => {
      for (let i = 0; i < times; i++) {
        await vi.advanceTimersByTimeAsync(2000);
        await flushPendingTurnsProjectionForTests();
      }
    };

    await scan(150);
    const pauses = sentAt.slice(1).map((at, index) => at - (sentAt[index] ?? 0));
    expect(pauses.length).toBeGreaterThan(3);
    expect(pauses.length).toBeLessThan(12);
    expect(pauses).toEqual([...pauses].sort((left, right) => left - right));
    expect(new Set(sentMessages(fake))).toEqual(new Set(["lost-answer-1"]));

    onTurnStart(fake);
    await scan(60);
    expect(await storage.listOutbox("ref_a")).toEqual([]);
    const settled = sentMessages(fake).length;
    await scan(60);
    expect(sentMessages(fake)).toHaveLength(settled);
  } finally {
    vi.useRealTimers();
  }
});

for (const state of ["blockedUnknown", "submitting"] as const) {
  test(`incompatible refresh preserves ${state} until a compatible snapshot arrives`, async () => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "upgrade-pending" });
    const record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    await storage.markAttempted(record.clientMutationId);
    if (state === "blockedUnknown") await storage.markUnknown(record.clientMutationId, state);
    storage.close();
    const fake = connectFakeClient("connecting");
    let status = "restartRequired";
    fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().refreshThread("ref_a");
    const inspector = new MutationOutboxIndexedDB();
    expect(await retryBlockedMutation(record.clientMutationId)).toBe(false);
    expect((await inspector.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
    status = "notLoaded";
    await threadsStore.getState().refreshThread("ref_a");
    expect(await retryBlockedMutation(record.clientMutationId)).toBe(false);
    expect((await inspector.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
    status = "idle";
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
    inspector.close();
  });
}

test("compatible refresh wins over a delayed incompatible receipt write", async () => {
  // Fresh-row re-queue needs a second distinct id; the first keeps the bare name.
  let mintedId = 0;
  const storage = new MutationOutboxIndexedDB({
    createMutationId: () => (++mintedId === 1 ? "delayed-upgrade" : `delayed-upgrade-${mintedId}`),
  });
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
    attachments: [],
    optimisticDisplay: { text: "sentinel" },
  });
  await storage.markAttempted(record.clientMutationId);
  const writeStarted = deferred<void>();
  const releaseWrite = deferred<void>();
  const markUnknown = storage.markUnknown.bind(storage);
  vi.spyOn(storage, "markUnknown").mockImplementation(async (id, state) => {
    writeStarted.resolve();
    await releaseWrite.promise;
    return markUnknown(id, state);
  });
  // The re-queued work settles under the FRESH row's key (the receipt names
  // the wire id the pair shares), so the gate watches any successful
  // settlement of the ref's work.
  const settled = deferred<void>();
  const settleReceipt = storage.settleReceipt.bind(storage);
  vi.spyOn(storage, "settleReceipt").mockImplementation(async (id, projectionState) => {
    const result = await settleReceipt(id, projectionState);
    if (result) settled.resolve();
    return result;
  });
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  let status = "restartRequired";
  fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
  const receipt = deferred<{ receipt: ReturnType<typeof mutationReceipt> }>();
  fake.on("turn/queue", () => receipt.promise);
  fake.emitReady();
  const firstRead = threadsStore.getState().ensureThread("ref_a");
  await writeStarted.promise;
  status = "idle";
  const refresh = threadsStore.getState().refreshThread("ref_a");
  await flushIndexedDBUntil(() => threadsStore.getState().threads.get("ref_a")?.status.type === "idle");
  expect(threadsStore.getState().threads.get("ref_a")?.status.type).toBe("idle");
  releaseWrite.resolve();
  await Promise.all([firstRead, refresh]);
  await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
  // The compatible refresh re-queues through the endpoint's mint: the row
  // that dispatches is a FRESH one carrying the wire id inside its payload,
  // while the old row settles terminal superseded (keeping its id and
  // evidence) - the delayed incompatible write lands on the dead predecessor
  // only and cannot resurrect it.
  expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("superseded");
  const rows = await storage.listOutbox("ref_a");
  const freshRow = rows.find((row) => row.clientMutationId !== record.clientMutationId);
  expect(freshRow).toMatchObject({ state: "submitting" });
  expect(freshRow?.payload.clientMutationId).toBe(record.clientMutationId);
  expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  receipt.resolve({ receipt: mutationReceipt(record.clientMutationId) });
  await settled.promise;
  // The receipt settles the WHOLE wire pair: nothing of the composition
  // lingers pinned once its outcome is proven.
  expect(await storage.getOutbox(record.clientMutationId)).toBeUndefined();
  expect(await storage.listOutbox("ref_a")).toHaveLength(0);
});

test.each([false, true])(
  "stopped refresh retains an overlapping blocking obligation (reconnect=%s)",
  async (reconnect) => {
    // Fresh-row re-queue needs a second distinct id; the first keeps the bare name.
    let mintedId = 0;
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => (++mintedId === 1 ? "overlapping-stop" : `overlapping-stop-${mintedId}`),
    });
    const record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    await storage.markAttempted(record.clientMutationId);
    const scanStarted = deferred<void>();
    const releaseScan = deferred<void>();
    const listOutbox = storage.listOutbox.bind(storage);
    let held = false;
    vi.spyOn(storage, "listOutbox").mockImplementation(async (ref) => {
      const records = await listOutbox(ref);
      if (ref && !held && threadsStore.getState().threads.get(ref)?.status.type === "restartRequired") {
        held = true;
        scanStarted.resolve();
        await releaseScan.promise;
      }
      return records;
    });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let status = "restartRequired";
    fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    fake.emitReady();
    const firstRead = threadsStore.getState().ensureThread("ref_a");
    await scanStarted.promise;
    status = "notLoaded";
    if (reconnect) {
      fake.emitStateChange("reconnecting");
      fake.emitReady();
    }
    const refresh = threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => threadsStore.getState().threads.get("ref_a")?.status.type === "notLoaded");
    expect(threadsStore.getState().threads.get("ref_a")?.status.type).toBe("notLoaded");
    releaseScan.resolve();
    await Promise.all([firstRead, refresh]);
    expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
    status = "idle";
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  },
);

for (const failure of ["listOutbox", "markUnknown"] as const) {
  test.each([false, true])(
    `restart blocking survives ${failure} failure and stopped refresh (overlap=%s)`,
    async (overlap) => {
      // Fresh-row re-queue needs a second distinct id; the first keeps the bare name.
      let mintedId = 0;
      const storage = new MutationOutboxIndexedDB({
        createMutationId: () => (++mintedId === 1 ? "failed-restart-block" : `failed-restart-block-${mintedId}`),
      });
      const record = await storage.enqueueIntent({
        targetRef: "ref_a",
        method: "turn/queue",
        payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
        attachments: [],
        optimisticDisplay: { text: "sentinel" },
      });
      await storage.markAttempted(record.clientMutationId);
      const blockingStarted = deferred<void>();
      const releaseFailure = deferred<void>();
      let faultEnabled = true;
      let held = false;
      const failStorage = async () => {
        if (!held) {
          held = true;
          blockingStarted.resolve();
          await releaseFailure.promise;
        }
        throw new DOMException("IndexedDB transaction aborted", "AbortError");
      };
      if (failure === "listOutbox") {
        const listOutbox = storage.listOutbox.bind(storage);
        vi.spyOn(storage, "listOutbox").mockImplementation(async (ref) => {
          if (
            faultEnabled &&
            ref &&
            (held || threadsStore.getState().threads.get(ref)?.status.type === "restartRequired")
          )
            await failStorage();
          return listOutbox(ref);
        });
      } else {
        const markUnknown = storage.markUnknown.bind(storage);
        vi.spyOn(storage, "markUnknown").mockImplementation(async (id, state) => {
          if (faultEnabled && state === "blockedUnknown") await failStorage();
          return markUnknown(id, state);
        });
      }
      setMutationStorageForTests(storage);
      const fake = connectFakeClient("connecting");
      let status = "restartRequired";
      fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
      fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
      fake.emitReady();
      const firstRead = threadsStore
        .getState()
        .ensureThread("ref_a")
        .catch(() => undefined);
      await blockingStarted.promise;
      let stopped: Promise<unknown> | undefined;
      if (overlap) {
        status = "notLoaded";
        stopped = threadsStore
          .getState()
          .refreshThread("ref_a")
          .catch(() => undefined);
        await flushIndexedDBUntil(() => threadsStore.getState().threads.get("ref_a")?.status.type === "notLoaded");
      }
      releaseFailure.resolve();
      await firstRead;
      status = "notLoaded";
      await (stopped ??
        threadsStore
          .getState()
          .refreshThread("ref_a")
          .catch(() => undefined));
      expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("submitting");
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
      faultEnabled = false;
      await threadsStore.getState().refreshThread("ref_a");
      expect((await storage.getOutbox(record.clientMutationId))?.state).toBe("blockedUnknown");
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
      status = "idle";
      await threadsStore.getState().refreshThread("ref_a");
      await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
    },
  );
}

test("periodic discovery recovers failed compatible reconciliation after storage returns", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "recovery-after-storage" });
    await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    let faultEnabled = false;
    let failures = 0;
    const listOutbox = storage.listOutbox.bind(storage);
    vi.spyOn(storage, "listOutbox").mockImplementation(async (ref) => {
      if (
        faultEnabled &&
        ref &&
        (failures > 0 || threadsStore.getState().threads.get(ref)?.status.type === "restartRequired")
      ) {
        failures += 1;
        throw new DOMException("IndexedDB transaction aborted", "AbortError");
      }
      return listOutbox(ref);
    });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let status = "restartRequired";
    fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await settleCallerContinuations();
    faultEnabled = true;
    await threadsStore
      .getState()
      .refreshThread("ref_a")
      .catch(() => undefined);
    expect(failures).toBeGreaterThan(0);
    status = "idle";
    await threadsStore
      .getState()
      .refreshThread("ref_a")
      .catch(() => undefined);
    expect(threadsStore.getState().threads.get("ref_a")?.status.type).toBe("idle");
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
    expect(failures).toBeGreaterThan(1);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);
    faultEnabled = false;
    await vi.advanceTimersByTimeAsync(2000);
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(false);
  } finally {
    vi.useRealTimers();
  }
});

test("periodic discovery recovers reconciliation after the final durable record settles", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "last-record" });
    await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    let faultEnabled = false;
    const listOutbox = storage.listOutbox.bind(storage);
    vi.spyOn(storage, "listOutbox").mockImplementation(async (ref) => {
      const records = await listOutbox(ref);
      if (faultEnabled && ref && records.length === 0)
        throw new DOMException("IndexedDB transaction aborted", "AbortError");
      return records;
    });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let compatible = false;
    fake.on("thread/read", () =>
      readResponse("ref_a", {
        status: { type: compatible ? "idle" : "restartRequired" },
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          queue: { revision: 1, clientMutationIds: compatible ? ["last-record"] : [] },
        },
      }),
    );
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await settleCallerContinuations();
    compatible = true;
    faultEnabled = true;
    await threadsStore
      .getState()
      .refreshThread("ref_a")
      .catch(() => undefined);
    expect(await storage.listTargetRefs()).toEqual([]);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);
    faultEnabled = false;
    await vi.advanceTimersByTimeAsync(2000);
    await flushIndexedDBUntil(() => !threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a"));
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(false);
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
  } finally {
    vi.useRealTimers();
  }
});

// A pending receipt retires the outbox row but leaves an accepted display copy.
async function leaveWaitingCopy(storage: MutationOutboxIndexedDB, queueEntryIds?: string[]) {
  const { clientMutationId } = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "waiting" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "waiting" }] },
  });
  await storage.markAttempted(clientMutationId);
  await storage.settleReceipt(clientMutationId, "pending", queueEntryIds);
  return clientMutationId;
}

test.each(["focus", "interval", "peer", "authority", "storage", "failed focus"])(
  "idle discovery parks unchanged work until %s",
  async (wake) => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "performance"] });
    const databaseName = "idle-recovery";
    const indexedDB = new IDBFactory();
    const storage = new MutationOutboxIndexedDB({ indexedDB, databaseName });
    const peer = new MutationOutboxIndexedDB({ indexedDB, databaseName });
    try {
      const enqueue = (targetRef: string) =>
        peer.enqueueIntent({
          targetRef,
          method: "turn/queue",
          payload: { ref: targetRef, input: [{ type: "text", text: "sentinel" }] },
          attachments: [],
          optimisticDisplay: null,
        });
      for (const ref of ["ref_b", "ref_c"]) {
        await enqueue(ref);
        await peer.cancelUnattempted(ref);
      }
      setMutationStorageForTests(storage);
      const fake = connectMutationClient();
      await threadsStore.getState().ensureThread("ref_a");
      await flushPendingTurnsProjectionForTests();
      const tick = async () => {
        await vi.advanceTimersByTimeAsync(2000);
        await flushPendingTurnsProjectionForTests();
      };
      const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;
      const before = reads();
      if (wake === "focus") {
        const queued = await leaveWaitingCopy(peer, ["q1"]);
        fake.on("thread/read", ({ ref }) => {
          const response = readResponse(ref ?? "ref_a");
          if (ref === "ref_a") response.thread.evener.queue = { revision: 1, ids: ["q1"], clientMutationIds: [queued] };
          return response;
        });
      }
      // A Stop or a saved session without authority leaves the attempted send
      // parked. In the latter case, even a submitting follower cannot move.
      const { clientMutationId } = await enqueue("ref_a");
      await peer.markAttempted(clientMutationId);
      await peer.markUnknown(clientMutationId, "blockedUnknown");
      const follower = wake === "authority" || wake === "failed focus" ? await enqueue("ref_a") : undefined;
      if (follower) {
        fake.on("thread/read", ({ ref }) => {
          const response = readResponse(ref ?? "ref_a");
          response.thread.evener.mutationStateAuthoritative = false;
          return response;
        });
        fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
      } else await peer.cancelUnattempted("ref_a");
      const slowRead = wake === "peer" ? deferred<ThreadReadResponse>() : undefined;
      if (slowRead) fake.on("thread/read", () => slowRead.promise);
      await tick();
      expect(reads()).toBe(before + 1);
      if (slowRead) {
        // A successful history read can span the next discovery tick.
        await tick();
        await vi.advanceTimersByTimeAsync(1000);
        slowRead.resolve(readResponse("ref_a"));
        await flushPendingTurnsProjectionForTests();
      }
      expect((await peer.getOutbox(clientMutationId))?.state).toBe("blockedUnknown");
      if (!follower) expect((await peer.getOutbox(clientMutationId))?.stopFenced).toBe(true);
      const tx = vi.spyOn(IDBDatabase.prototype, "transaction");
      for (let i = 0; i < 4; i++) await tick();
      const transactions = tx.mock.contexts.filter((db) => (db as IDBDatabase).name === databaseName).length;
      expect({ reads: reads() - before - 1, transactions }).toEqual({ reads: 0, transactions: 4 });
      expect((await peer.getOutbox(clientMutationId))?.state).toBe("blockedUnknown");
      expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);
      // The next real wake or bounded recheck must still pick up late proof.
      const accepted = [clientMutationId];
      fake.on("thread/read", ({ ref }) => {
        const response = readResponse(ref ?? "ref_a");
        if (ref === "ref_a") response.thread.evener.queue = { revision: 2, clientMutationIds: accepted };
        return response;
      });
      if (wake === "focus" || wake === "failed focus") {
        if (wake === "failed focus")
          vi.spyOn(storage, "scanTargetRefs").mockRejectedValueOnce(new MutationStorageTimeoutError());
        window.dispatchEvent(new Event("focus"));
        await flushPendingTurnsProjectionForTests();
        if (wake === "failed focus") {
          expect(reads()).toBe(before + 1);
          await tick();
        }
      } else if (wake === "peer" || wake === "storage") {
        const later = await enqueue("ref_a");
        await peer.markAttempted(later.clientMutationId);
        await peer.markUnknown(later.clientMutationId, "blockedUnknown");
        accepted.push(later.clientMutationId);
        if (wake === "storage") {
          const fault = wedgeOutboxReads(storage);
          fault.arm();
          await tick();
          expect(reads()).toBe(before + 1);
          fault.lift();
          // A composer read after storage returns supplies no delivery evidence.
          await refreshPendingTurnsProjection("ref_a");
          await flushPendingTurnsProjectionForTests();
        }
        await tick();
      } else {
        for (let i = 4; i < 30; i++) await tick();
      }
      expect(await peer.listOutbox("ref_a")).toEqual([]);
      expect(fake.calls.filter((call) => call.method === "turn/queue").map((call) => call.params)).toEqual(
        follower ? [expect.objectContaining({ clientMutationId: follower.clientMutationId })] : [],
      );
      expect(reads()).toBe(before + 2);
    } finally {
      peer.close();
      vi.useRealTimers();
    }
  },
);

// A waiting message leaves an accepted display copy as its only durable
// record, so listTargetRefs keeps naming the ref for as long as it waits.
// Discovery must not re-transfer the transcript every two seconds for state
// the client already holds. The acceptance itself is a durable change, so one
// read is owed: that is the read that carries a pending reply or settles the
// copy against authoritative state. Once that read publishes, the poll stops
// until the next durable change reopens it.
test("periodic discovery stops re-reading a hydrated waiting ref until a durable change", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    let minted = 0;
    const storage = new MutationOutboxIndexedDB({
      createMutationId: () => (++minted === 1 ? "waiting-send" : `waiting-send-${minted}`),
    });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    fake.on("thread/read", () =>
      readResponse("ref_a", {
        status: { type: "idle" },
        evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: { revision: 1 } },
      }),
    );
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    // ensureThread resolves on model publication; the explicit refresh waits
    // for its durable reconciliation too, so the first interval below is not
    // gated by a reconcile still in flight.
    await threadsStore.getState().refreshThread("ref_a");
    await settleCallerContinuations();
    const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;
    // Each discovery pass fires the read and its durable reconciliation; both
    // must settle before the next interval can be judged, or a later pass
    // would skip on the still-pending reconciliation rather than on the gate.
    const drain = () => flushIndexedDBUntil(() => false, 60);
    // A hydrated ref is not polled: with no durable record naming it, the
    // interval has nothing to discover.
    const hydratedReads = reads();
    await vi.advanceTimersByTimeAsync(2000);
    await drain();
    expect(reads()).toBe(hydratedReads);
    await leaveWaitingCopy(storage);
    expect(await storage.listOutbox("ref_a")).toEqual([]);
    expect(await storage.listTargetRefs()).toEqual(["ref_a"]);

    // The acceptance advanced the ref's mutation generation. The next pass is
    // the one read that carries any reply or settlement, then the snapshot is
    // current and further passes have nothing to recover. The idle pass above
    // found no durable work, so the interval is partway through its backoff:
    // this unannounced write lands on the second tick, not the next one.
    const readsBefore = reads();
    await vi.advanceTimersByTimeAsync(4000);
    await flushIndexedDBUntil(() => reads() > readsBefore);
    expect(reads()).toBe(readsBefore + 1);
    await drain();
    await vi.advanceTimersByTimeAsync(2000);
    await drain();
    expect(reads()).toBe(readsBefore + 1);

    // A real invalidation - another accepted copy landing - reopens the gate
    // for exactly one read, and the poll stops again.
    await leaveWaitingCopy(storage);
    await vi.advanceTimersByTimeAsync(2000);
    await flushIndexedDBUntil(() => reads() > readsBefore + 1);
    expect(reads()).toBe(readsBefore + 2);
    await drain();
    await vi.advanceTimersByTimeAsync(2000);
    await drain();
    expect(reads()).toBe(readsBefore + 2);

    // Live work another tab enqueued is not a generation change this tab
    // observed, so only the fresh outbox read can see it. It must read, and
    // once that row settles into another accepted copy the poll stops again.
    const peer = new MutationOutboxIndexedDB({ createMutationId: () => "peer-send" });
    try {
      await peer.enqueueIntent({
        targetRef: "ref_a",
        method: "turn/queue",
        payload: { ref: "ref_a", input: [{ type: "text", text: "peer" }] },
        attachments: [],
        optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "peer" }] },
      });
      await vi.advanceTimersByTimeAsync(2000);
      await flushIndexedDBUntil(() => reads() > readsBefore + 2);
      expect(reads()).toBe(readsBefore + 3);
      await peer.settleReceipt("peer-send", "pending");
      await drain();
      await vi.advanceTimersByTimeAsync(2000);
      await drain();
      expect(reads()).toBe(readsBefore + 3);
    } finally {
      peer.close();
    }
    expect(await storage.listOutbox("ref_a")).toEqual([]);
    expect(await storage.listTargetRefs()).toEqual(["ref_a"]);
  } finally {
    vi.useRealTimers();
  }
});

test.each(["active", "idle"])(
  "recovered %s descendant without uncertain messages permits new sends",
  async (status) => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "fresh-descendant-send" });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let snapshot = readResponse("ref_a", { status: { type: "restartRequired" } });
    fake.on("thread/read", (params) => ({ ...snapshot, requestGeneration: params.requestGeneration }));
    const delivered = deferred<void>();
    fake.on("turn/queue", (params) => {
      delivered.resolve();
      return { receipt: mutationReceipt(params.clientMutationId) };
    });
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().refreshThread("ref_a");
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(true);
    snapshot = readResponse("ref_a", { status: { type: status } });
    Object.assign(snapshot.thread.evener, { mutationStateAuthoritative: false, kind: "subagent" });
    await threadsStore.getState().refreshThread("ref_a");
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(false);
    expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(false);
    await threadsStore.getState().queue("ref_a", "new message after restart");
    await delivered.promise;
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  },
);

test.each(["active", "idle"])(
  "recovered %s descendant with a never-attempted intent permits delivery",
  async (status) => {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "unsent-descendant-send" });
    await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "unsent" }] },
      attachments: [],
      optimisticDisplay: { text: "unsent" },
    });
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let snapshot = readResponse("ref_a", { status: { type: "restartRequired" } });
    fake.on("thread/read", (params) => ({ ...snapshot, requestGeneration: params.requestGeneration }));
    const delivered = deferred<void>();
    fake.on("turn/queue", (params) => {
      delivered.resolve();
      return { receipt: mutationReceipt(params.clientMutationId) };
    });
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await threadsStore.getState().refreshThread("ref_a");
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(true);
    snapshot = readResponse("ref_a", { status: { type: status } });
    Object.assign(snapshot.thread.evener, { mutationStateAuthoritative: false, kind: "subagent" });
    await threadsStore.getState().refreshThread("ref_a");
    expect(threadsStore.getState().restartBlockingObligations.has("ref_a")).toBe(false);
    expect(threadsStore.getState().mutationAuthorityRefs.has("ref_a")).toBe(false);

    await delivered.promise;
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
  },
);

// A storage failure on the outbox's read path: while armed, every per-ref
// listOutbox read rejects - by default with the adapter's watchdog error, the
// same shape a never-answering IndexedDB open produces. The bound real read
// is returned so a test can still inspect rows while the fault is armed.
function wedgeOutboxReads(
  storage: MutationOutboxIndexedDB,
  storageError: () => unknown = () => new MutationStorageTimeoutError(),
) {
  let armed = false;
  const readOutbox = storage.listOutbox.bind(storage);
  vi.spyOn(storage, "listOutbox").mockImplementation(async (ref) => {
    if (armed && ref) throw storageError();
    return readOutbox(ref);
  });
  return {
    arm: () => {
      armed = true;
    },
    lift: () => {
      armed = false;
    },
    readOutbox,
  };
}

// A full origin is not a wedge: IndexedDB refuses the write at once with
// QuotaExceededError. The outbox is local persistence only, so the send still
// goes out as a plain RPC, exactly as it does through a wedge; the refusal is
// final, so the ladder does not retry it. Nothing durable pins the ref.
test("a send whose durable write the browser refuses for quota goes out directly and pins nothing", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");
  onTurnStart(fake);
  const unsubscribed = nextHandledRequest(fake, "thread/unsubscribe", () => ({}));
  const add = vi.spyOn(IDBObjectStore.prototype, "add").mockImplementationOnce(() => {
    throw new DOMException("storage full", "QuotaExceededError");
  });
  await threadsStore.getState().send("ref_a", "sent from a full origin");
  expect(add).toHaveBeenCalledTimes(1);
  const sent = fake.calls.filter((call) => call.method === "turn/start");
  expect(sent, "the send from a full origin never reached the daemon").toHaveLength(1);
  expect((sent[0]?.params as { clientMutationId?: string } | undefined)?.clientMutationId).toBeTruthy();
  expect(await storage.listOutbox()).toEqual([]);
  threadsStore.getState().releaseThread("ref_a");
  await waitFor(() => expect(threadsStore.getState().threads.has("ref_a")).toBe(false));
  await unsubscribed;
});

// The direct send has no durable row to hydrate from, so the payload it builds
// in memory carries the dehydrated placeholders. Hydration has to put the bytes
// back and strip the identity metadata, or the daemon receives an attachment it
// cannot materialize.
test("a quota-refused send dispatches hydrated image and file attachments without client identity", async () => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "quota-hydration" });
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", (params) =>
    readResponse(params.ref ?? "ref_a", {
      evener: { ref: params.ref ?? "ref_a", capabilities: { ...CAPABILITIES, fileInput: true }, queue: {} },
    }),
  );
  await threadsStore.getState().ensureThread("ref_a");
  onTurnStart(fake);
  const unsubscribed = nextHandledRequest(fake, "thread/unsubscribe", () => ({}));
  const add = vi.spyOn(IDBObjectStore.prototype, "add").mockImplementationOnce(() => {
    throw new DOMException("storage full", "QuotaExceededError");
  });
  await threadsStore.getState().send("ref_a", "sending two attachments", [
    { marker: 1, mediaType: "image/png", data: "aGVsbG8=", name: "pic.png" },
    { marker: 2, kind: "file", mediaType: "application/pdf", data: "JVBERi0=", name: "doc.pdf" },
  ]);
  expect(add).toHaveBeenCalledTimes(1);
  const sent = fake.calls.filter((call) => call.method === "turn/start");
  expect(sent, "the attachment send never reached the daemon").toHaveLength(1);
  const input = (sent[0]?.params as { input?: Array<Record<string, unknown>> } | undefined)?.input ?? [];
  expect(input).toEqual([
    { type: "text", text: "sending two attachments" },
    { type: "image", mediaType: "image/png", name: "pic.png", data: "aGVsbG8=", metadata: { marker: "1" } },
    { type: "file", mediaType: "application/pdf", name: "doc.pdf", data: "JVBERi0=", metadata: { marker: "2" } },
  ]);
  expect(JSON.stringify(input)).not.toContain("attachmentRefId");
  expect(JSON.stringify(input)).not.toContain("contentSha");
  expect(await storage.listOutbox()).toEqual([]);
  threadsStore.getState().releaseThread("ref_a");
  await waitFor(() => expect(threadsStore.getState().threads.has("ref_a")).toBe(false));
  await unsubscribed;
});

// Behind an undelivered durable send the fallback refuses rather than jump
// it, and only that earlier durable row keeps the ref pinned.
test("a refused write behind an undelivered durable send fails and preserves only the durable pin", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  await threadsStore.getState().send("ref_a", "already saved");
  vi.spyOn(IDBObjectStore.prototype, "add").mockImplementationOnce(() => {
    throw new DOMException("storage full", "QuotaExceededError");
  });
  await expect(threadsStore.getState().send("ref_a", "not saved")).rejects.toBeInstanceOf(MutationStorageError);
  expect(await storage.listOutbox()).toHaveLength(1);
  threadsStore.getState().releaseThread("ref_a");
  expect(threadsStore.getState().threads.has("ref_a")).toBe(true);
});

// A reconciliation that storage unavailability fails is not a mutation-state
// fact: the same wedge that fences the durable write also fails the reconcile
// read. Recording it as a genuine failure would fence the direct-dispatch
// fallback and strand every send behind a page reload, so a storage-unavailable
// reconcile records the ref as storage-blocked - the slice the send fallback
// may admit - while every other failure keeps its old, fencing meaning. A
// retired connection fails the read at once instead of timing out, and is
// just as much a storage failure.
test.each([
  { failure: "a storage timeout", storageError: () => new MutationStorageTimeoutError() },
  { failure: "a retired connection", storageError: () => new DOMException("closing", "InvalidStateError") },
  { failure: "an aborted transaction", storageError: () => new DOMException("aborted", "AbortError") },
])("a reconciliation that $failure fails records the ref as storage-blocked, not failed", async ({ storageError }) => {
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => "storage-blocked-reconcile" });
  await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
    attachments: [],
    optimisticDisplay: { text: "sentinel" },
  });
  const wedge = wedgeOutboxReads(storage, storageError);
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  fake.on("thread/read", () => readResponse("ref_a", { status: { type: "idle" } }));
  fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await settleCallerContinuations();
  wedge.arm();
  await threadsStore
    .getState()
    .refreshThread("ref_a")
    .catch(() => undefined);
  expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);
  expect(threadsStore.getState().mutationReconciliationFailures.has("ref_a")).toBe(false);
});

// A genuine reconcile failure must survive a later storage-timeout reconcile:
// the timeout adds the storage-blocked record but does not supersede the real
// failure, so the failures fence - and the fallback refusal it carries - hold
// through the wedge until a successful reconcile clears both.
test("a storage-timeout reconcile does not erase a genuine reconciliation failure", async () => {
  const storage = new MutationOutboxIndexedDB();
  const wedge = wedgeOutboxReads(storage);
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await ensureActiveMutationTarget(fake, "ref_a");
  onTurnStart(fake);

  // The genuine failure: a blocked shared record or a real reconcile conflict.
  threadsStore.setState({ mutationReconciliationFailures: new Set(["ref_a"]) });
  wedge.arm();
  await threadsStore
    .getState()
    .refreshThread("ref_a")
    .catch(() => undefined);
  expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);
  expect(threadsStore.getState().mutationReconciliationFailures.has("ref_a")).toBe(true);

  timeOutDurableEnqueues(storage);
  await expect(threadsStore.getState().send("ref_a", "sent while both fences hold")).rejects.toBeInstanceOf(
    MutationStorageTimeoutError,
  );
  expect(fake.calls.filter((call) => call.method === "turn/start")).toEqual([]);
});

// The storage-blocked fence must self-heal, not stick: discovery retries the
// ref on every pass, and once storage answers the reconcile succeeds, the
// slice clears, and the durable dispatcher resumes the ref's queued row - so a
// transient wedge costs a wedge-long dispatch pause, not a reload. The
// sentinel row parks behind the restart fence while the wedge is armed, so
// the healthy hydrate can never race its dispatch out first.
test("periodic discovery recovers a storage-blocked reconciliation after storage returns", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB({ createMutationId: () => "storage-blocked-recovery" });
    await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/queue",
      payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
      attachments: [],
      optimisticDisplay: { text: "sentinel" },
    });
    const wedge = wedgeOutboxReads(storage);
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    let status = "restartRequired";
    fake.on("thread/read", () => readResponse("ref_a", { status: { type: status } }));
    fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
    fake.emitReady();
    // Hydrate behind the restart fence: the healthy reconcile runs, but the
    // sentinel row stays parked, so no healthy window can dispatch it before
    // the wedge lands.
    await threadsStore.getState().ensureThread("ref_a");
    await settleCallerContinuations();
    wedge.arm();
    status = "idle";
    await threadsStore
      .getState()
      .refreshThread("ref_a")
      .catch(() => undefined);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);
    // The sentinel row is still parked: nothing left while the reconcile was
    // wedged.
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(0);

    wedge.lift();
    await vi.advanceTimersByTimeAsync(2000);
    await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === "turn/queue"));
    expect(fake.calls.filter((call) => call.method === "turn/queue")).toHaveLength(1);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(false);
    expect(threadsStore.getState().mutationReconciliationFailures.has("ref_a")).toBe(false);
  } finally {
    vi.useRealTimers();
  }
});

// The union clause: a storage-blocked ref with NO durable row is invisible to
// every row-driven discovery trigger, so only the storage-blocked slice's own
// membership in the discovery pass can retry its reconcile. Without that
// clause the slice would stick until a manual refresh or a reload.
test("periodic discovery retries a storage-blocked ref that has no durable row", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB();
    const wedge = wedgeOutboxReads(storage);
    setMutationStorageForTests(storage);
    const fake = connectFakeClient("connecting");
    fake.on("thread/read", () => readResponse("ref_a", { status: { type: "idle" } }));
    fake.emitReady();
    await threadsStore.getState().ensureThread("ref_a");
    await settleCallerContinuations();
    wedge.arm();
    await threadsStore
      .getState()
      .refreshThread("ref_a")
      .catch(() => undefined);
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);

    wedge.lift();
    await vi.advanceTimersByTimeAsync(2000);
    await flushIndexedDBUntil(() => !threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a"));
    expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(false);
  } finally {
    vi.useRealTimers();
  }
});

// The record-level gate: a storage-blocked ref cannot answer the ordering
// questions a Retry press asks, so the press refuses and the canceled row
// stays put until discovery's retry reconciles. The press is otherwise
// admissible here - idle, authoritative, nothing pending - so the refusal
// isolates the storage-blocked clause.
test("a storage-blocked ref refuses a queued record's Retry press", async () => {
  const indexedDB = new IDBFactory();
  const databaseName = "evener-mutation-outbox-storage-blocked-retry";
  const seeder = new MutationOutboxIndexedDB({ indexedDB, databaseName });
  const record = await seeder.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "sentinel" }] },
    attachments: [],
    optimisticDisplay: { text: "sentinel" },
  });
  await seeder.cancelUnattempted("ref_a");
  seeder.close();

  const storage = new MutationOutboxIndexedDB({ indexedDB, databaseName });
  const wedge = wedgeOutboxReads(storage);
  setMutationStorageForTests(storage);
  const fake = connectFakeClient("connecting");
  fake.on("thread/read", () => readResponse("ref_a", { status: { type: "idle" } }));
  fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  fake.emitReady();
  await threadsStore.getState().ensureThread("ref_a");
  await settleCallerContinuations();

  wedge.arm();
  await threadsStore
    .getState()
    .refreshThread("ref_a")
    .catch(() => undefined);
  expect(threadsStore.getState().mutationReconciliationStorageBlocked.has("ref_a")).toBe(true);

  expect(await retryBlockedMutation(record.clientMutationId)).toBe(false);
  // The row is untouched: still canceled, and nothing reached the daemon.
  expect((await wedge.readOutbox("ref_a")).map((row) => row.state)).toEqual(["canceled"]);
  expect(fake.calls.filter((call) => call.method === "turn/queue")).toEqual([]);
});

const messageCalls = (fake: ReturnType<typeof connectMutationClient>) =>
  fake.calls.filter((call) => ["turn/start", "turn/queue", "turn/steer"].includes(call.method));

function answerMessages(fake: ReturnType<typeof connectMutationClient>): void {
  onTurnStart(fake);
  fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
  fake.on("turn/steer", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
}

test.each(["same page", "reloaded page"])(
  "messages written while the hub is away go out once and in order after the reconnect, %s",
  async (page) => {
    let storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    let fake = connectMutationClient();
    answerMessages(fake);
    await threadsStore.getState().ensureThread("ref_a");
    fake.emitStateChange("reconnecting");

    await threadsStore.getState().send("ref_a", "first");
    await threadsStore.getState().queue("ref_a", "second");
    await threadsStore.getState().steer("ref_a", "third");

    const written = await storage.listOutbox("ref_a");
    expect(written).toMatchObject([
      { method: "turn/start", state: "submitting", attempted: false },
      { method: "turn/queue", state: "submitting", attempted: false },
      { method: "turn/steer", state: "submitting", attempted: false },
    ]);
    expect(messageCalls(fake)).toEqual([]);

    if (page === "reloaded page") {
      resetThreadsStoreForTests();
      resetConnectionStoreForTests();
      storage = new MutationOutboxIndexedDB();
      setMutationStorageForTests(storage);
      fake = connectFakeClient("connecting");
      fake.on("thread/read", (params) => readResponse(params.ref ?? "ref_a"));
      answerMessages(fake);
    }
    fake.emitReady();

    await waitFor(async () => expect(await storage.listOutbox("ref_a")).toEqual([]));
    expect(messageCalls(fake).map((call) => call.params)).toMatchObject(
      written.map((record) => ({ clientMutationId: record.clientMutationId })),
    );
  },
);

test("a Stop from another tab holds a message written while the hub is away", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  answerMessages(fake);
  await threadsStore.getState().ensureThread("ref_a");
  fake.emitStateChange("reconnecting");
  // Holds the press between its Stop capture and its own write.
  const captured = deferred<void>();
  const stopped = deferred<void>();
  const readStopEpoch = storage.readStopEpoch.bind(storage);
  vi.spyOn(storage, "readStopEpoch").mockImplementationOnce(async (ref) => {
    const epoch = await readStopEpoch(ref);
    captured.resolve();
    await stopped.promise;
    return epoch;
  });
  const pressed = threadsStore.getState().send("ref_a", "pressed before the Stop");
  await captured.promise;
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted("ref_a");
  otherTab.close();
  stopped.resolve();
  await pressed;
  await threadsStore.getState().send("ref_a", "pressed after the Stop");

  fake.emitReady();
  await waitFor(async () => expect(await storage.listOutbox("ref_a")).toMatchObject([{ state: "canceled" }]));
  expect(messageCalls(fake)).toHaveLength(1);
});

test("a message pressed on a client that cannot reconnect is refused and not stored", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  await threadsStore.getState().ensureThread("ref_a");

  fake.emitStateChange("reconnecting");
  fake.terminalReason = "protocol";
  await expect(threadsStore.getState().send("ref_a", "words")).rejects.toBeInstanceOf(Error);
  fake.terminalReason = null;
  fake.emitStateChange("closed");
  await expect(threadsStore.getState().send("ref_a", "words")).rejects.toBeInstanceOf(Error);

  expect(await storage.listOutbox()).toEqual([]);
});

test.each(["no storage", "refused write"])(
  "a message that cannot be stored while the hub is away is refused, %s",
  async (kind) => {
    if (kind === "no storage") vi.stubGlobal("indexedDB", undefined);
    else {
      const storage = new MutationOutboxIndexedDB();
      storage.enqueueIntent = async () => {
        throw new DOMException("full", "QuotaExceededError");
      };
      setMutationStorageForTests(storage);
    }
    try {
      const fake = connectMutationClient();
      answerMessages(fake);
      await threadsStore.getState().ensureThread("ref_a");
      fake.emitStateChange("reconnecting");
      await expect(threadsStore.getState().send("ref_a", "words")).rejects.toBeInstanceOf(Error);
      fake.emitReady();
      await settleCallerContinuations();
      expect(messageCalls(fake)).toEqual([]);
    } finally {
      vi.unstubAllGlobals();
    }
  },
);
// One message is on the wire when the origin fills up: every write is refused
// from then on, and reads keep answering. `answer` settles the hub's reply to
// that message; the hub answers later requests at once. `delivered` lists what
// the hub took, once per mutation id, in the order it took it.
async function fillOriginBehindFirst(method: "turn/start" | "turn/drainAsSteer") {
  let minted = 0;
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => `durable-${++minted}` });
  // The queued message that a drain consumes; its display copy is still kept.
  const queued = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input: [{ type: "text", text: "queued" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/queue", input: [{ type: "text", text: "queued" }] },
  });
  await storage.settleReceipt(queued.clientMutationId, "pending");
  setMutationStorageForTests(storage);

  const origin = { full: false, refusedWrites: 0 };
  for (const name of ["add", "put", "delete"] as const) {
    const write = IDBObjectStore.prototype[name] as (...args: unknown[]) => IDBRequest;
    vi.spyOn(IDBObjectStore.prototype, name).mockImplementation(function (this: IDBObjectStore, ...args: unknown[]) {
      if (!origin.full) return write.apply(this, args) as never;
      origin.refusedWrites += 1;
      throw new DOMException("storage full", "QuotaExceededError");
    });
  }

  const fake = connectMutationClient();
  if (method === "turn/start") await threadsStore.getState().ensureThread("ref_a");
  else await ensureActiveMutationTarget(fake, "ref_a");
  const answer = deferred<void>();
  const taken = new Set<string>();
  const delivered: string[] = [];
  const take = async (params: { clientMutationId: string; input?: unknown }) => {
    const text = (params.input as Array<{ text?: string }>)[0]?.text ?? "";
    if (text === "first") await answer.promise;
    if (taken.has(params.clientMutationId)) return;
    taken.add(params.clientMutationId);
    delivered.push(text);
  };
  fake.on("turn/start", async (params) => {
    await take(params);
    return {
      turn: { id: "turn_1", status: "inProgress", itemsView: "" },
      receipt: mutationReceipt(params.clientMutationId),
    };
  });
  fake.on("turn/drainAsSteer", async (params) => {
    await take(params);
    return {
      receipt: {
        ...mutationReceipt(params.clientMutationId),
        consumedClientMutationIds: [queued.clientMutationId],
      },
    };
  });
  const send = async (text: string): Promise<void> => {
    if (method === "turn/start") await threadsStore.getState().send("ref_a", text);
    else await threadsStore.getState().drainAsSteer("ref_a", text);
  };

  await send("first");
  await flushIndexedDBUntil(() => fake.calls.some((call) => call.method === method));
  origin.full = true;
  return { fake, storage, origin, answer, delivered, send };
}

test.each(["turn/start", "turn/drainAsSteer"] as const)(
  "a delivered %s whose settle a full origin refuses holds back no later send, and settles once writes work",
  async (method) => {
    const { storage, origin, answer, delivered, send } = await fillOriginBehindFirst(method);
    answer.resolve();
    await flushIndexedDBUntil(() => origin.refusedWrites > 0);
    await settleCallerContinuations();

    await send("second");
    expect(delivered).toEqual(["first", "second"]);

    // The durable row still stands as undelivered when the outbox is read again.
    await threadsStore.getState().refreshThread("ref_a");
    expect((await storage.listOutbox("ref_a")).map((row) => row.state)).toEqual(["submitting"]);
    await send("third");
    expect(delivered).toEqual(["first", "second", "third"]);

    origin.full = false;
    await threadsStore.getState().refreshThread("ref_a");
    await flushIndexedDBUntil(async () => (await storage.listOutbox("ref_a")).length === 0);
    expect(await storage.listOutbox("ref_a")).toEqual([]);
    expect(delivered).toEqual(["first", "second", "third"]);
  },
);

test("a delivery that only the transcript proves frees later sends although a full origin refuses its settle", async () => {
  const { fake, storage, origin, answer, delivered, send } = await fillOriginBehindFirst("turn/start");
  const [row] = await storage.listOutbox("ref_a");
  // The reply is lost; the session's history names the message.
  answer.reject(new Error("connection lost"));
  await settleCallerContinuations();
  fake.on("thread/read", () =>
    readResponse("ref_a", {
      turns: [
        {
          id: "turn_1",
          status: "completed",
          itemsView: "",
          items: [{ id: "item_1", type: "userMessage", text: "first", clientMutationId: row?.clientMutationId }],
        },
      ],
    }),
  );
  await threadsStore
    .getState()
    .refreshThread("ref_a")
    .catch(() => undefined);
  await flushIndexedDBUntil(() => origin.refusedWrites > 0);
  await settleCallerContinuations();
  await send("second");
  expect(delivered).toEqual(["second"]);
});

test.each([
  { outcome: "no answer", settle: () => undefined },
  {
    outcome: "a lost answer",
    settle: (answer: { reject(error: unknown): void }) => answer.reject(new Error("connection lost")),
  },
  {
    outcome: "a refusal",
    settle: (answer: { reject(error: unknown): void }) =>
      answer.reject(
        new WireError("refused", -32000, {
          clientMutationId: "durable-2",
          mutationOutcome: "notAccepted",
          retryDisposition: "none",
        }),
      ),
  },
])("with $outcome to an earlier message a full origin still refuses the next send", async ({ settle }) => {
  const { answer, delivered, send } = await fillOriginBehindFirst("turn/start");
  settle(answer);
  await settleCallerContinuations();
  await expect(send("second")).rejects.toBeInstanceOf(MutationStorageError);
  // A read of the outbox proves no delivery either.
  await threadsStore.getState().refreshThread("ref_a");
  await expect(send("second")).rejects.toBeInstanceOf(MutationStorageError);
  expect(delivered).toEqual([]);
});
