// @vitest-environment jsdom

import type { Thread, ThreadReadResponse } from "@evener/appwire-client";
import { ownPendingSend, ownPendingTurnInput } from "@evener/appwire-client/state/mutation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBFactory, IDBObjectStore } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { appliedReceipt } from "../../../../mutationReceiptTestUtils";
import "../../../../testing/cloneableBlob";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { IndexedDBTranscriptCachePort } from "../../../../stores/indexedDBTranscriptCache";
import { setMutationClientIdentityForTests } from "../../../../stores/mutationClientIdentity";
import type { MutationOutboxRecord } from "../../../../stores/mutationOutbox";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import {
  flushLiveWrite,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  TRANSCRIPT_ITEM_PAGE_SIZE,
} from "../../../../stores/outlineTranscriptSync";
import { holdIndexedDBEvent, holdNextWriteTransaction } from "../../../../stores/testing/stalledIndexedDB";
import {
  acquireBackgroundThread,
  consumedQueueEntriesFor,
  hasBlockedUnknown,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "../../../../stores/threads";
import { mutationReceipt, readResponse } from "../../../../stores/threadsSessionActionsTestUtils";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES, emitHistoryUpdated } from "../../../../threadTestUtils";
import { useColdStartSkeleton } from "../../coldStart";
import { readComposerDraft, writeComposerDraft } from "../draft";
import { composerAvailability } from "../submissionAvailability";
import {
  discardRecoveryPendingTurn,
  pendingTurnEntries,
  refreshPendingTurnsProjection,
  resendRecoveryPendingTurn,
  resetPendingTurnsStoreForTests,
  submitWithPendingTracking,
  updateRecoveryPendingTurn,
  useAwaitingFirstFrameSend,
  useBlockedMutationEntries,
  usePendingMessages,
  usePendingTurnEntries,
  useRecoveryEntries,
  useRetryPendingState,
} from "./pendingTurnsStore";
import {
  flushPendingTurnsProjectionForTests,
  startFlushPastEmptyRoundForTests,
} from "./testing/flushPendingTurnsProjection";

function thread(overrides: Partial<Thread> = {}): Thread {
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
    ...overrides,
  };
}

async function connect(overrides: Partial<Thread> = {}): Promise<FakeClient> {
  const fake = new FakeClient("ready");
  fake.on("thread/read", (): ThreadReadResponse => ({ thread: thread(overrides) }));
  connectionStore.getState().connect(fake);
  await threadsStore.getState().ensureThread("ref_a");
  return fake;
}

// The default thread() fixture advertises no skillInput capability (an
// absent capability reads exactly like a false one); this variant opts the
// target in for the skill-selection tests below.
async function connectSkillCapable(): Promise<FakeClient> {
  return connect({
    evener: { ...thread().evener, capabilities: { ...thread().evener.capabilities, skillInput: true } },
  });
}

// Holds durable-store reads open until the test releases them, so a test can
// assert against the projection while a read is in flight. `first` holds the
// first matching read only; `count` holds that many and resolves `reached`
// once the last has started; otherwise every matching read is held and
// `reached` resolves on the first.
function holdStoreReads(store: "recovery" | "outbox", options: { first?: boolean; count?: number } = {}) {
  const getAll = IDBObjectStore.prototype.getAll;
  const limit = options.first ? 1 : (options.count ?? Number.POSITIVE_INFINITY);
  const announceAt = options.first ? 1 : (options.count ?? 1);
  const holds: ReturnType<typeof holdIndexedDBEvent>[] = [];
  let announce: (() => void) | undefined;
  const reached = new Promise<void>((resolve) => {
    announce = resolve;
  });
  const spy = vi.spyOn(IDBObjectStore.prototype, "getAll").mockImplementation(function (this: IDBObjectStore, ...args) {
    const request = getAll.apply(this, args);
    if (this.name === store && holds.length < limit) {
      const hold = holdIndexedDBEvent(request, "success");
      holds.push(hold);
      if (holds.length === announceAt) announce?.();
    }
    return request;
  });
  return {
    reached,
    holds,
    spy,
    release: () => {
      for (const hold of holds) hold.release();
    },
    restore: () => spy.mockRestore(),
  };
}

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  setMutationClientIdentityForTests(undefined);
  localStorage.clear();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("the plain pendingTurnEntries read returns the same empty-array reference when nothing is pending", async () => {
  await connect();
  const first = pendingTurnEntries("ref_a");
  const second = pendingTurnEntries("ref_a");
  expect(first).toEqual([]);
  expect(first).toBe(second);
});

test("an action becomes pending only after its durable enqueue commits", async () => {
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));

  expect(pending.result.current).toEqual([]);
  await act(async () => {
    await threadsStore.getState().send("ref_a", "hello");
  });
  await flushPendingTurnsProjectionForTests();

  expect(pending.result.current).toEqual([expect.objectContaining({ text: "hello" })]);
});

test("usePendingTurnEntries returns the same entries array across a submittingRefs-only write", async () => {
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await act(async () => {
    await threadsStore.getState().send("ref_a", "hello");
  });
  await flushPendingTurnsProjectionForTests();
  const entriesBefore = pending.result.current;
  expect(entriesBefore).toEqual([expect.objectContaining({ text: "hello" })]);

  // beginSubmission/endSubmission only touch submittingRefs - not outbox,
  // optimistic, submittedHere or the thread model this hook's entries
  // actually depend on - so the getSnapshot cache must not recompute here.
  await act(async () => {
    await submitWithPendingTracking({ ref: "ref_a", text: "unrelated", onFailure: vi.fn() }, () => Promise.resolve());
  });

  expect(pending.result.current).toBe(entriesBefore);
});

test("a committed submission releases its caller while recovery projection reads are stalled", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect();
  fake.on("turn/steer", () => new Promise<never>(() => undefined));
  await flushPendingTurnsProjectionForTests();
  const reads = holdStoreReads("recovery");
  let accepted = false;
  const onFailure = vi.fn();
  const submit = submitWithPendingTracking({ ref: "ref_a", text: "one send", onFailure }, () =>
    threadsStore.getState().steer("ref_a", "one send"),
  ).then(() => {
    accepted = true;
  });
  try {
    await reads.reached;
    expect(await storage.listOutbox()).toHaveLength(1);
    expect(accepted).toBe(true);
    expect(onFailure).not.toHaveBeenCalled();
  } finally {
    reads.restore();
    reads.release();
    await submit;
    await flushPendingTurnsProjectionForTests();
  }
});

test.each([
  [undefined, undefined],
  [undefined, "ref_a"],
  ["ref_a", undefined],
  ["ref_a", "ref_a"],
])("a failed newer refresh fences an older pending snapshot (%s then %s)", async (olderRef, ref) => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "settled send" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "settled send" }] },
  });
  const reads = holdStoreReads("recovery", { first: true });
  const older = refreshPendingTurnsProjection(olderRef);
  try {
    await reads.reached;
    await storage.settleApplied(record.clientMutationId);
    reads.spy.mockImplementationOnce(() => {
      throw new Error("storage read failed");
    });
    expect(await refreshPendingTurnsProjection(ref)).toBe(false);
    await act(async () => {
      reads.release();
      await older;
    });
    expect(pending.result.current).toEqual([]);
  } finally {
    reads.restore();
    reads.release();
    await older;
    await flushPendingTurnsProjectionForTests();
  }
});

test("an older all-target projection cannot erase a newly committed send", async () => {
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();
  const reads = holdStoreReads("recovery", { first: true });
  const oldRead = refreshPendingTurnsProjection();
  try {
    await reads.reached;
    await act(async () => threadsStore.getState().send("ref_a", "keep the committed send"));
    expect(pending.result.current).toHaveLength(1);
    await act(async () => {
      reads.release();
      await oldRead;
    });
    expect(pending.result.current).toHaveLength(1);
  } finally {
    reads.restore();
    reads.release();
    await flushPendingTurnsProjectionForTests();
  }
});

// RoboRev Medium (PR 2862, round 9): readProjectionIntoStore marked a ref
// loaded whenever its read merely resolved, even when a newer read had already
// superseded it (apply() filtered the target out). The resume-only predicate
// then read "loaded, no uncertainty" from the still-empty projection while the
// winning read was outstanding, so a send could fold a resume ahead of the
// blocked or queued rows that winning read had yet to publish. Readiness must
// follow the fence's own ownership check: only a read still current for the ref
// marks it loaded.
test("a durable read a newer read superseded does not mark its ref loaded", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const ref = "ref_a";
  // Start the mutation runtime and let its one-shot startup discovery scan run
  // to completion. That scan is untracked by the projection-work tracker and
  // fires an all-targets refresh of its own; draining it here keeps it from
  // superseding the reads this test drives. The scan names no ref (nothing is
  // tracked yet), so the reset below starts the ref unloaded for our reads.
  await refreshPendingTurnsProjection(ref);
  for (let turn = 0; turn < 20; turn += 1) await new Promise((resolve) => setTimeout(resolve, 0));
  resetPendingTurnsStoreForTests();
  // One durable read issues TWO recovery-store getAll requests on this tree -
  // the target's own rows, then the displayed-ref half of the persistence
  // read - so the two reads together hold four, and the fourth is the newer
  // read's pair completing.
  const reads = holdStoreReads("recovery", { count: 4 });
  try {
    const older = refreshPendingTurnsProjection(ref);
    const newer = refreshPendingTurnsProjection(ref);
    await reads.reached;
    await Promise.all(reads.holds.map((hold) => hold.reached));
    // Neither read has resolved yet: the ref is not loaded, so the predicate
    // fails closed.
    expect(hasBlockedUnknown(ref)).toBe(true);
    // The older read resolves first, already superseded by the newer one.
    // Both of its recovery getAlls release together.
    reads.holds[0]?.release();
    reads.holds[1]?.release();
    await older;
    // The superseded read must NOT mark the ref loaded: the winning read is
    // still outstanding, and its rows are not visible yet.
    expect(hasBlockedUnknown(ref)).toBe(true);
    reads.holds[2]?.release();
    reads.holds[3]?.release();
    await newer;
    // The winning read is now the current word for the ref, so it loads.
    expect(hasBlockedUnknown(ref)).toBe(false);
  } finally {
    reads.restore();
    reads.release();
    await flushPendingTurnsProjectionForTests();
  }
});

// RoboRev Medium (PR 2862, round 11): loadedRefs kept a ref loaded once its
// read resolved and never invalidated that state when a NEWER durable read
// began. A blockedUnknown written after the last read therefore sat unseen
// while the newer read was in flight, and the resume-only predicate read
// "loaded, no uncertainty" from the stale projection - folding a resume ahead
// of the row. Readiness must be invalidated when a refresh starts, and restored
// only by the read that still owns the ref when it resolves.
test("a ref does not read as loaded while a newer durable read is in flight", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const ref = "ref_a";
  await connect();
  await flushPendingTurnsProjectionForTests();
  // Drain the runtime's one-shot startup discovery scan (an untracked
  // all-targets refresh of its own) so it cannot supersede the read below.
  for (let turn = 0; turn < 20; turn += 1) await new Promise((resolve) => setTimeout(resolve, 0));
  // Load the ref: its durable outbox is empty, so it reads as loaded with no
  // uncertainty.
  await refreshPendingTurnsProjection(ref);
  expect(hasBlockedUnknown(ref)).toBe(false);

  // A durable blockedUnknown the loaded projection has not seen yet.
  const record = await storage.enqueueIntent({
    targetRef: ref,
    method: "turn/start",
    payload: { ref, input: [{ type: "text", text: "newly uncertain" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "newly uncertain" }] },
  });
  await storage.markUnknown(record.clientMutationId, "blockedUnknown");

  // Hold the next durable read so the refresh stays in flight with its rows
  // unpublished.
  const getAll = IDBObjectStore.prototype.getAll;
  let hold: ReturnType<typeof holdIndexedDBEvent> | undefined;
  let announceRead: (() => void) | undefined;
  const readStarted = new Promise<void>((resolve) => {
    announceRead = resolve;
  });
  const spy = vi.spyOn(IDBObjectStore.prototype, "getAll").mockImplementation(function (this: IDBObjectStore, ...args) {
    const request = getAll.apply(this, args);
    if (this.name === "outbox" && !hold) {
      hold = holdIndexedDBEvent(request, "success");
      void hold.reached.then(() => announceRead?.());
    }
    return request;
  });
  const refresh = refreshPendingTurnsProjection(ref);
  try {
    await readStarted;
    // The read is in flight and its rows are not published yet: the ref must
    // not read as loaded, so the predicate fails closed instead of trusting the
    // stale "no uncertainty" answer.
    expect(hasBlockedUnknown(ref)).toBe(true);
    hold?.release();
    await refresh;
    // The read owns the ref again: loaded, reflecting the newly written row.
    expect(hasBlockedUnknown(ref)).toBe(true);
    // Prove it is loaded rather than merely still failing closed: settling the
    // row and re-reading clears the predicate.
    await storage.settleApplied(record.clientMutationId);
    await refreshPendingTurnsProjection(ref);
    expect(hasBlockedUnknown(ref)).toBe(false);
  } finally {
    spy.mockRestore();
    hold?.release();
    await refresh;
    await flushPendingTurnsProjectionForTests();
  }
});

// The all-targets branch of the same rule: a read that covers every tracked ref
// must fail each of them closed while it is in flight, so a stale projection
// cannot answer for any of them before the read publishes.
test("an all-targets refresh fails a tracked ref closed while its read is in flight", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const ref = "ref_a";
  await connect();
  await flushPendingTurnsProjectionForTests();
  for (let turn = 0; turn < 20; turn += 1) await new Promise((resolve) => setTimeout(resolve, 0));
  await refreshPendingTurnsProjection(ref);
  expect(hasBlockedUnknown(ref)).toBe(false);

  const record = await storage.enqueueIntent({
    targetRef: ref,
    method: "turn/start",
    payload: { ref, input: [{ type: "text", text: "newly uncertain" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "newly uncertain" }] },
  });
  await storage.markUnknown(record.clientMutationId, "blockedUnknown");

  const getAll = IDBObjectStore.prototype.getAll;
  let hold: ReturnType<typeof holdIndexedDBEvent> | undefined;
  let announceRead: (() => void) | undefined;
  const readStarted = new Promise<void>((resolve) => {
    announceRead = resolve;
  });
  const spy = vi.spyOn(IDBObjectStore.prototype, "getAll").mockImplementation(function (this: IDBObjectStore, ...args) {
    const request = getAll.apply(this, args);
    if (this.name === "outbox" && !hold) {
      hold = holdIndexedDBEvent(request, "success");
      void hold.reached.then(() => announceRead?.());
    }
    return request;
  });
  const refresh = refreshPendingTurnsProjection();
  try {
    await readStarted;
    expect(hasBlockedUnknown(ref)).toBe(true);
    hold?.release();
    await refresh;
    expect(hasBlockedUnknown(ref)).toBe(true);
    await storage.settleApplied(record.clientMutationId);
    await refreshPendingTurnsProjection(ref);
    expect(hasBlockedUnknown(ref)).toBe(false);
  } finally {
    spy.mockRestore();
    hold?.release();
    await refresh;
    await flushPendingTurnsProjectionForTests();
  }
});

// RoboRev Medium (PR 2862, round 11): loadedRefs kept a ref loaded once its
// read resolved and never invalidated that state when a NEWER durable read
// began. A blockedUnknown written after the last read therefore sat unseen
// while the newer read was in flight, and the resume-only predicate read
// "loaded, no uncertainty" from the stale projection - folding a resume ahead
// of the row. Readiness must be invalidated when a refresh starts, and restored
// only by the read that still owns the ref when it resolves.
//
// The all-targets branch of the same rule: a read that covers every tracked ref
// must fail each of them closed while it is in flight, so a stale projection
// cannot answer for any of them before the read publishes.
test.each([
  ["a ref refresh", "ref_a"],
  ["an all-targets refresh", undefined],
])("%s fails a tracked ref closed while its read is in flight", async (_refreshKind, refreshRef) => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const ref = "ref_a";
  await connect();
  await flushPendingTurnsProjectionForTests();
  // Drain the runtime's one-shot startup discovery scan (an untracked
  // all-targets refresh of its own) so it cannot supersede the read below.
  for (let turn = 0; turn < 20; turn += 1) await new Promise((resolve) => setTimeout(resolve, 0));
  // Load the ref: its durable outbox is empty, so it reads as loaded with no
  // uncertainty.
  await refreshPendingTurnsProjection(ref);
  expect(hasBlockedUnknown(ref)).toBe(false);

  // A durable blockedUnknown the loaded projection has not seen yet.
  const record = await storage.enqueueIntent({
    targetRef: ref,
    method: "turn/start",
    payload: { ref, input: [{ type: "text", text: "newly uncertain" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "newly uncertain" }] },
  });
  await storage.markUnknown(record.clientMutationId, "blockedUnknown");

  // Hold the next durable read so the refresh stays in flight with its rows
  // unpublished.
  const reads = holdStoreReads("outbox", { first: true });
  const refresh = refreshPendingTurnsProjection(refreshRef);
  try {
    await reads.reached;
    // The read is in flight and its rows are not published yet: the ref must
    // not read as loaded, so the predicate fails closed instead of trusting the
    // stale "no uncertainty" answer.
    expect(hasBlockedUnknown(ref)).toBe(true);
    reads.release();
    await refresh;
    // The read owns the ref again: loaded, reflecting the newly written row.
    expect(hasBlockedUnknown(ref)).toBe(true);
    // Prove it is loaded rather than merely still failing closed: settling the
    // row and re-reading clears the predicate.
    await storage.settleApplied(record.clientMutationId);
    await refreshPendingTurnsProjection(ref);
    expect(hasBlockedUnknown(ref)).toBe(false);
  } finally {
    reads.restore();
    reads.release();
    await refresh;
    await flushPendingTurnsProjectionForTests();
  }
});

test("a local commit failure reports the exact error and never creates optimistic state", async () => {
  const failure = new Error("IndexedDB commit failed");
  const onFailure = vi.fn();
  const pending = renderHook(() => usePendingTurnEntries("ref_a"));

  await expect(
    submitWithPendingTracking({ ref: "ref_a", text: "keep me", onFailure }, () => Promise.reject(failure)),
  ).rejects.toBe(failure);

  expect(onFailure).toHaveBeenCalledWith(failure);
  expect(pending.result.current).toEqual([]);
});

test("a send with skill selections carries them in the durable input after the text", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connectSkillCapable();
  fake.on("turn/start", () => new Promise<never>(() => undefined));

  await act(async () => {
    await threadsStore.getState().send("ref_a", "hello", undefined, ["pkg:probe"]);
  });
  await flushPendingTurnsProjectionForTests();

  const records = await storage.listOutbox("ref_a");
  expect(records).toHaveLength(1);
  expect(records[0]?.payload.input).toEqual([
    { type: "text", text: "hello" },
    { type: "skill", name: "pkg:probe" },
  ]);
});

test("the store refuses skill selections unless the target advertises the skillInput capability", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();

  await expect(threadsStore.getState().send("ref_a", "hi", undefined, ["pkg:probe"])).rejects.toThrow(
    "skill selections are not supported on this target",
  );
  expect(await storage.listOutbox("ref_a")).toEqual([]);
});

test("the skillInput gate measures the names the wire would actually carry", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));

  // A list that canonicalizes to nothing sends zero skill items, so a target
  // without the capability must not refuse it: the gate has to measure the same
  // canonical list buildComposerInput sends.
  await act(async () => {
    await threadsStore.getState().send("ref_a", "hello", undefined, ["   ", ""]);
  });
  await flushPendingTurnsProjectionForTests();

  const records = await storage.listOutbox("ref_a");
  expect(records).toHaveLength(1);
  expect(records[0]?.payload.input).toEqual([{ type: "text", text: "hello" }]);
});

test("a committed submission clears a stored draft only when its text and selections both match", async () => {
  writeComposerDraft("ref_a", { text: "with skills", skillNames: ["pkg:probe"] });
  const onFailure = vi.fn();

  await submitWithPendingTracking({ ref: "ref_a", text: "with skills", skillNames: ["pkg:probe"], onFailure }, () =>
    Promise.resolve(),
  );

  expect(onFailure).not.toHaveBeenCalled();
  expect(readComposerDraft("ref_a")).toEqual({ text: "", skillNames: [] });
});

test("a skill edit during a delayed commit keeps the stored draft", async () => {
  writeComposerDraft("ref_a", { text: "patient", skillNames: ["pkg:probe"] });
  let release!: () => void;
  const held = new Promise<void>((resolve) => {
    release = resolve;
  });
  const onFailure = vi.fn();
  const submit = submitWithPendingTracking(
    { ref: "ref_a", text: "patient", skillNames: ["pkg:probe"], onFailure },
    () => held,
  );

  writeComposerDraft("ref_a", { text: "patient", skillNames: ["pkg:other"] });
  release();
  await submit;

  expect(readComposerDraft("ref_a")).toEqual({ text: "patient", skillNames: ["pkg:other"] });
});

test("recovery update and resend carry skill selections in their durable input", async () => {
  let mutationId = 0;
  const storage = new MutationOutboxIndexedDB({ createMutationId: () => `mutation-${++mutationId}` });
  setMutationStorageForTests(storage);
  const original = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "recover me" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "recover me" }] },
  });
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  const fake = await connectSkillCapable();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  await refreshPendingTurnsProjection("ref_a");

  expect(
    await updateRecoveryPendingTurn(
      original.clientMutationId,
      "ref_a",
      "edited",
      [],
      ["pkg:probe"],
      undefined,
      undefined,
      undefined,
      undefined,
      0,
      { [original.clientMutationId]: 0 },
    ),
  ).toBeDefined();
  expect((await storage.getRecovery(original.clientMutationId))?.payload.input).toEqual([
    { type: "text", text: "edited" },
    { type: "skill", name: "pkg:probe" },
  ]);

  expect(
    await resendRecoveryPendingTurn(
      original.clientMutationId,
      "ref_a",
      "send",
      "edited",
      [],
      ["pkg:probe"],
      undefined,
      undefined,
      undefined,
      { [original.clientMutationId]: 1 },
    ),
  ).toMatchObject({ status: "sent" });
  const outbox = await storage.listOutbox("ref_a");
  expect(outbox).toHaveLength(1);
  expect(outbox[0]?.payload.input).toEqual([
    { type: "text", text: "edited" },
    { type: "skill", name: "pkg:probe" },
  ]);
});

test("recovery resend is refused the same way when the target lacks the skillInput capability", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const original = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "retry this" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "retry this" }] },
  });
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  await connect();
  await refreshPendingTurnsProjection("ref_a");

  await expect(
    resendRecoveryPendingTurn(original.clientMutationId, "ref_a", "send", "retry this", [], ["pkg:probe"]),
  ).rejects.toThrow("skill selections are not supported on this target");
  expect((await storage.getRecovery(original.clientMutationId))?.payload.input).toEqual([
    { type: "text", text: "retry this" },
  ]);
});

// The settle helper can only await what registered with trackProjectionWork.
// A submit whose work registers no earlier than its own completion is therefore
// invisible to a flush that starts first: round one finds nothing outstanding,
// declares the projection settled, and the test asserts against a pre-commit
// snapshot. That is kata 3p22's flake, and it is a property, not a rate - so
// this test pins the property and never counts failures.
test("a flush cannot settle while a submit is still in flight", async () => {
  let releaseSubmit: () => void = () => undefined;
  const submitting = new Promise<void>((resolve) => {
    releaseSubmit = resolve;
  });

  const submitted = submitWithPendingTracking(
    { ref: "ref_a", text: "in flight", onFailure: () => undefined },
    () => submitting,
  );

  const flush = await startFlushPastEmptyRoundForTests();
  // If the submit is tracked, the flush cannot return here.
  expect(flush.isDone()).toBe(false);

  releaseSubmit();
  await submitted;
  await flush.done;
  expect(flush.isDone()).toBe(true);
});

// Durable work that starts outside this file is tracked by the storage itself:
// every transaction the mutation storage runs registers when it starts, so a
// Force stop's cancellation or the dispatcher settling a receipt after its RPC
// answers holds a flush open as surely as a submit does. Each row holds a real
// write's completion.
test.each<
  [string, readonly string[], (storage: MutationOutboxIndexedDB, clientMutationId: string) => Promise<unknown>]
>([
  ["a Force stop's cancellation", ["outbox", "sequences"], (storage) => storage.cancelUnattempted("ref_a")],
  [
    "the dispatcher's receipt settlement",
    ["outbox", "optimistic", "recovery"],
    (storage, clientMutationId) => storage.settleReceipt(clientMutationId, "reflected"),
  ],
])("a flush cannot settle while %s write is still in flight", async (_name, stores, write) => {
  const storage = new MutationOutboxIndexedDB();
  const input = [{ type: "text" as const, text: "in flight" }];
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input },
  });
  await flushPendingTurnsProjectionForTests();
  const held = holdNextWriteTransaction(stores);
  const writing = write(storage, record.clientMutationId);
  await held.reached;

  const flush = await startFlushPastEmptyRoundForTests();
  // If the storage registers the write, the flush cannot return here.
  expect(flush.isDone()).toBe(false);

  held.release();
  await writing;
  await flush.done;
  expect(flush.isDone()).toBe(true);
  storage.close();
});

// The flush above waits inside act(), so durable work with no completion left
// parks the caller there until vitest abandons the whole test - and an
// abandoned act() leaves React's act queue open for the rest of the FILE, so
// every later render produces nothing and one stall becomes dozens of
// unrelated failures (issue #1187). The per-round tripwire is what turns that
// back into one named failure, in the test that caused it; without this test a
// regression that clears the timer or swallows its rejection restores the hang
// silently, and the only symptom is a file that fails 33 ways again.
test("a flush that can never settle trips instead of hanging inside act", async () => {
  let releaseSubmit: () => void = () => undefined;
  const stalled = new Promise<void>((resolve) => {
    releaseSubmit = resolve;
  });
  const submitted = submitWithPendingTracking(
    { ref: "ref_a", text: "never settles", onFailure: () => undefined },
    () => stalled,
  );

  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  try {
    // The rejection handler is attached before the clock moves: the rejection
    // lands while the timers advance, and handling it only afterwards would be
    // an unhandled rejection in that window.
    const flushing = flushPendingTurnsProjectionForTests();
    const rejected = expect(flushing).rejects.toBeInstanceOf(Error);
    await vi.advanceTimersByTimeAsync(60_000);
    await rejected;
  } finally {
    vi.useRealTimers();
  }

  releaseSubmit();
  await submitted;
  await flushPendingTurnsProjectionForTests();
});

test("another tab's durable send is not claimed as this client's submission", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  // Another tab submits: the shared outbox carries its record, attributed to
  // that tab's client identity.
  setMutationClientIdentityForTests("tab-a");
  const foreign = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "other tab's send" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "other tab's send" }] },
  });
  expect(foreign.originClientId).toBe("tab-a");
  // This tab reads the same shared storage, and the daemon later re-describes
  // the same submission in its authoritative projection.
  setMutationClientIdentityForTests("tab-b");
  const fake = await connect({
    evener: {
      ref: "ref_a",
      activeTurnId: "turn_1",
      capabilities: thread().evener.capabilities,
      queue: { revision: 1 },
      pendingMutations: [
        {
          clientMutationId: foreign.clientMutationId,
          method: "turn/start",
          input: [{ type: "text", text: "other tab's send" }],
          executionState: "claimed",
          projectionState: "pending",
        },
      ],
    },
  });
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();

  // The entry must be visible - the send is real and in flight - but it is
  // NOT this client's, both as the durable projection describes it and once
  // the daemon's projection takes over the same id: tier-6 routing must not
  // queue this tab's next message behind another tab's send.
  const entry = pending.result.current.find((candidate) => candidate.id === foreign.clientMutationId);
  expect(entry).toBeDefined();
  expect(entry?.fromThisClient).toBe(false);
});

// A composer send whose durable write storage refused goes out as a plain
// request: no outbox row, no optimistic row, nothing durable anywhere. The
// daemon's authoritative projection still lists the send as pending under its
// clientMutationId, and the pending store has no durable record to derive
// provenance from. Without a provenance seam the row reads as another
// client's: no ghost and ownPendingSend false, so a fast second Send routes as
// turn/start and the daemon refuses it while the first turn runs.
test("a storage-fallback direct send is claimed as this client's on the authoritative reread", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect({ status: { type: "idle" } });
  const sentId = new Promise<string>((resolve) => {
    fake.on("turn/start", (params) => {
      resolve(params.clientMutationId);
      return {
        turn: { id: "turn_1", status: "inProgress", itemsView: "" },
        receipt: mutationReceipt(params.clientMutationId),
      };
    });
  });
  // A full origin refuses the durable write at once; the send still leaves as
  // a plain RPC under an id nothing durable records.
  vi.spyOn(IDBObjectStore.prototype, "add").mockImplementationOnce(() => {
    throw new DOMException("storage full", "QuotaExceededError");
  });
  await threadsStore.getState().send("ref_a", "fallback send");
  const clientMutationId = await sentId;
  expect(await storage.listOutbox()).toEqual([]);

  // The daemon's authoritative read lists the send as pending. The thread is
  // idle, so absent this client's provenance the send's own entry would not
  // count and the next Send would route as turn/start.
  fake.on("thread/read", () => ({
    thread: thread({
      status: { type: "idle" },
      evener: {
        ...thread().evener,
        activeTurnId: undefined,
        pendingMutations: [
          {
            clientMutationId,
            method: "turn/start",
            input: [{ type: "text", text: "fallback send" }],
            executionState: "claimed",
            projectionState: "pending",
          },
        ],
      },
    }),
  }));
  await threadsStore.getState().refreshThread("ref_a");
  await flushPendingTurnsProjectionForTests();

  const entries = pendingTurnEntries("ref_a", "send");
  expect(entries).toEqual([
    expect.objectContaining({ id: clientMutationId, source: "authoritative", fromThisClient: true }),
  ]);
  expect(ownPendingSend(entries)).toBe("sending");
  const model = threadsStore.getState().threads.get("ref_a");
  expect(model).toBeDefined();
  expect(
    composerAvailability(model!, ownPendingSend(entries), false, {
      uncertainMessages: false,
      stopInFlight: false,
      queuedNonSend: false,
      mutationStateAuthoritative: true,
    }),
  ).toEqual({ canSend: false, canQueue: true });
});

test("this client's own and unattributed durable sends stay claimed as its submissions", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  setMutationClientIdentityForTests("tab-b");
  const own = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "own send" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "own send" }] },
  });
  await connect();
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();
  const entry = pending.result.current.find((candidate) => candidate.id === own.clientMutationId);
  expect(entry?.fromThisClient).toBe(true);
});

test("another tab's send stays foreign once the receipt settles it into optimistic storage", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  // Another tab submits; the daemon accepts its send while this tab is open on
  // the same origin, so this tab's settle transition carries the record from
  // the shared outbox into optimistic storage.
  setMutationClientIdentityForTests("tab-a");
  const foreign = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "other tab's accepted send" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "other tab's accepted send" }] },
  });
  expect(foreign.originClientId).toBe("tab-a");
  setMutationClientIdentityForTests("tab-b");
  expect(await storage.settleReceipt(foreign.clientMutationId, "pending")).toBe(true);
  await connect();
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();

  // The accepted-but-unreflected send must still read as the other tab's:
  // the settle transition once rebuilt the record without provenance, which
  // made it unattributed and let this tab claim it for tier-6 routing.
  const entry = pending.result.current.find((candidate) => candidate.id === foreign.clientMutationId);
  expect(entry).toBeDefined();
  expect(entry?.source).toBe("optimistic");
  expect(entry?.fromThisClient).toBe(false);
});

test("recovery action wrappers refresh the durable projection", async () => {
  let mutationId = 0;
  const storage = new MutationOutboxIndexedDB({
    createMutationId: () => `mutation-${++mutationId}`,
  });
  setMutationStorageForTests(storage);
  const records = [];
  for (const text of ["edit", "discard", "resend"]) {
    records.push(
      await storage.enqueueIntent({
        targetRef: "ref_a",
        threadId: "thread_a",
        method: "turn/start",
        payload: { ref: "ref_a", input: [{ type: "text", text }] },
        attachments: [],
        optimisticDisplay: { method: "turn/start", input: [{ type: "text", text }] },
      }),
    );
  }
  for (const record of records) {
    await storage.transferToRecovery(record.clientMutationId, "rejected");
  }
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  await refreshPendingTurnsProjection("ref_a");

  const edited = await updateRecoveryPendingTurn(
    records[0]!.clientMutationId,
    "ref_a",
    "edited",
    [],
    undefined,
    undefined,
    undefined,
    undefined,
    undefined,
    0,
    { [records[0]!.clientMutationId]: 0 },
  );
  expect(edited).toBeDefined();
  expect(await discardRecoveryPendingTurn(records[1]!.clientMutationId, "ref_a", undefined, 0)).toBe(true);
  const resend = await resendRecoveryPendingTurn(
    records[2]!.clientMutationId,
    "ref_a",
    "send",
    "resent",
    [],
    undefined,
    undefined,
    undefined,
    undefined,
    {
      [records[2]!.clientMutationId]: 0,
    },
  );
  expect(resend).toMatchObject({ status: "sent" });

  expect((await storage.getRecovery(records[0]!.clientMutationId))?.payload.input).toEqual([
    { type: "text", text: "edited" },
  ]);
  expect(await storage.getRecovery(records[1]!.clientMutationId)).toBeUndefined();
  expect(await storage.getRecovery(records[2]!.clientMutationId)).toBeUndefined();
});

// A send the daemon rejected, as the durable recovery row a composer offers.
async function enqueueRejectedSend(storage: MutationOutboxIndexedDB, text: string) {
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text }] },
    composerText: text,
  });
  await storage.transferToRecovery(record.clientMutationId, "rejected");
  return record;
}

// While its client is ready, the outbox rescans the shared storage every two
// seconds for writes no announcement brought to this tab, and every scan
// refreshes the projection. These two tests fake that interval, and nothing
// else, so each runs one scan when it chooses.
test("the outbox's interval scan re-renders nothing when the durable records have not changed", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const rejected = await enqueueRejectedSend(storage, "keep this draft");
    await connect();
    let renders = 0;
    const rows = renderHook(() => {
      renders += 1;
      return { recovery: useRecoveryEntries("ref_a"), blocked: useBlockedMutationEntries("ref_a") };
    });
    await flushPendingTurnsProjectionForTests();
    expect(rows.result.current.recovery).toEqual([
      expect.objectContaining({ clientMutationId: rejected.clientMutationId }),
    ]);
    const rendersBeforeScan = renders;
    const recoveryReads = vi.spyOn(storage, "listRecovery");

    vi.advanceTimersByTime(2_000);
    await flushPendingTurnsProjectionForTests();

    expect(recoveryReads).toHaveBeenCalled();
    expect(renders).toBe(rendersBeforeScan);
  } finally {
    vi.useRealTimers();
  }
});

test.each([false, true])("interval discovery publishes a silent recovery edit with parked work: %s", async (parked) => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const rejected = await enqueueRejectedSend(storage, "first draft");
    await connect({ evener: { ...thread().evener, mutationStateAuthoritative: true } });
    const recovery = renderHook(() => useRecoveryEntries("ref_a"));
    await flushPendingTurnsProjectionForTests();
    expect(recovery.result.current).toEqual([expect.objectContaining({ composerText: "first draft" })]);

    if (parked) {
      const { clientMutationId } = await storage.enqueueIntent(rejected);
      await storage.markAttempted(clientMutationId);
      await storage.markUnknown(clientMutationId, "blockedUnknown");
      await storage.cancelUnattempted("ref_a");
      vi.advanceTimersByTime(2_000);
      await flushPendingTurnsProjectionForTests();
      expect((await storage.getOutbox(clientMutationId))?.stopFenced).toBe(true);
    }

    // Another tab edits the row: the write lands in the shared storage, and
    // nothing announces it to this one.
    await storage.updateRecoveryInput(
      rejected.clientMutationId,
      [{ type: "text", text: "second draft" }],
      undefined,
      "second draft",
      undefined,
      undefined,
      undefined,
      0,
    );
    vi.advanceTimersByTime(2_000);
    await flushPendingTurnsProjectionForTests();

    expect(recovery.result.current).toEqual([expect.objectContaining({ composerText: "second draft" })]);
  } finally {
    vi.useRealTimers();
  }
});

test("a recovery resend publishes its handoff without waiting for recovery projection reads", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const original = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "retry this" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "retry this" }] },
  });
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const recovery = renderHook(() => useRecoveryEntries("ref_a"));
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  await flushPendingTurnsProjectionForTests();
  expect(recovery.result.current).toHaveLength(1);

  const reads = holdStoreReads("recovery");
  let accepted = false;
  const resend = resendRecoveryPendingTurn(
    original.clientMutationId,
    "ref_a",
    "send",
    "retry this",
    [],
    undefined,
    undefined,
    undefined,
    undefined,
    { [original.clientMutationId]: 0 },
  ).then((result) => {
    accepted = result.status === "sent";
  });
  try {
    await act(async () => {
      await reads.reached;
      await storage.listOutbox();
    });
    expect(accepted).toBe(true);
    expect(recovery.result.current).toHaveLength(0);
    expect(pending.result.current).toHaveLength(1);
  } finally {
    reads.restore();
    reads.release();
    await resend;
    await flushPendingTurnsProjectionForTests();
  }
});

test("authoritative pendingMutations reconstruct accepted steering without a browser registry", async () => {
  await connect({
    evener: {
      ...thread().evener,
      pendingMutations: [
        {
          clientMutationId: "mutation_1",
          method: "turn/steer",
          input: [{ type: "text", text: "patient steer" }],
          executionState: "accepted",
          projectionState: "reflected",
        },
      ],
    },
  });
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "steer"));

  expect(pending.result.current).toEqual([
    expect.objectContaining({
      id: "mutation_1",
      text: "patient steer",
      source: "authoritative",
    }),
  ]);
});

test("a background delivery stays out of pending messages after the live tail rolls past it", async () => {
  const ref = "local:steering";
  const turnId = "turn_1";
  setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
  const fake = connectReadyFakeClient((client) => {
    const init = client.initializeResult;
    if (!init) throw new Error("missing ready handshake");
    client.scriptHandshake({ ...init, features: { ...init.features, historyOutlineV1: true, threadTurnsList: true } });
    client.on("thread/read", () =>
      readResponse(ref, {
        status: { type: "active" },
        evener: {
          ref,
          activeTurnId: turnId,
          capabilities: ALL_CAPABILITIES,
          queue: { revision: 2, depth: 0, ids: [] },
          pendingMutations: ["delivered", "waiting"].map((clientMutationId) => ({
            clientMutationId,
            method: "turn/promoteQueuedAsSteer",
            input: [{ type: "text", text: "same" }],
            queueEntryIds: [`queue_${clientMutationId}`],
            executionState: "accepted",
            projectionState: "pending",
          })),
        },
      }),
    );
  });
  const background = acquireBackgroundThread(ref);
  try {
    await background.ready;
    await settleOutlineWritesForTests();
    const initial = renderHook(() => usePendingMessages(ref));
    expect(initial.result.current.map((row) => row.id)).toEqual(["delivered", "waiting"]);
    initial.unmount();
    const items = Array.from({ length: TRANSCRIPT_ITEM_PAGE_SIZE + 1 }, (_, entry) => ({
      id: `item_${entry}`,
      turnId,
      transcriptKey: `key_${entry}`,
      position: { entry, item: 0 },
      version: 1,
      status: "completed",
      ...(entry === 0
        ? { type: "steering", source: "user", clientMutationId: "delivered", text: "same" }
        : { type: "agentMessage", text: `reply_${entry}` }),
    }));
    emitHistoryUpdated(fake, ref, `thr_${ref}`, {
      snapshot: { incarnation: "inc-1", length: items.length },
      turns: [{ id: turnId, version: 1, status: "inProgress", itemsView: "full" }],
      items,
    });
    const session = outlineSessionForTests(ref);
    if (!session) throw new Error("missing outline session");
    await flushLiveWrite(session);
    const tail = threadsStore.getState().threads.get(ref)?.turns[0]?.items;
    expect(tail?.map((item) => item.id)).toEqual(items.slice(1).map((item) => item.id));
    const pending = renderHook(() => usePendingMessages(ref));
    expect(pending.result.current.map((row) => row.id)).toEqual(["waiting"]);
  } finally {
    cleanup();
    await background.release();
  }
});

test("an applied pending receipt settles transport without dropping optimistic send or cold-start state", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect();
  let applyReceipt!: () => void;
  const receiptGate = new Promise<void>((resolve) => {
    applyReceipt = resolve;
  });
  fake.on("turn/start", async (params) => {
    await receiptGate;
    return {
      receipt: appliedReceipt(params.clientMutationId, "thread_a", { projectionState: "pending" }),
      turn: { id: "turn_1", status: "inProgress", itemsView: "full" },
    };
  });
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  const coldStart = renderHook(() => useColdStartSkeleton("ref_a", threadsStore.getState().threads.get("ref_a")));
  await act(async () => {
    await threadsStore.getState().send("ref_a", "hello");
  });
  await flushPendingTurnsProjectionForTests();
  expect(pending.result.current).toEqual([expect.objectContaining({ method: "send", text: "hello" })]);

  const mutationId = pending.result.current[0]?.id;
  expect(mutationId).toBeDefined();
  if (!mutationId) return;
  const settleReceipt = storage.settleReceipt.bind(storage);
  let signalReceiptSettled!: () => void;
  const receiptSettled = new Promise<void>((resolve) => {
    signalReceiptSettled = resolve;
  });
  vi.spyOn(storage, "settleReceipt").mockImplementation(async (clientMutationId, projectionState) => {
    const settled = await settleReceipt(clientMutationId, projectionState);
    if (clientMutationId === mutationId) signalReceiptSettled();
    return settled;
  });
  applyReceipt();
  await receiptSettled;
  await act(async () => {
    await refreshPendingTurnsProjection("ref_a");
  });
  expect(await storage.listOutbox("ref_a")).toEqual([]);

  expect(pending.result.current).toEqual([expect.objectContaining({ method: "send", text: "hello" })]);
  expect(coldStart.result.current).toBe(true);
});

// RoboRev PR #1873 medium, the fresh review's cold-start finding: the
// skeleton counted every pending "send" entry, canceled ones included. A
// turn/start a Stop canceled before dispatch is provably never sent - no
// turn is coming because of it - so it must not hold the skeleton up; the
// session shows its empty state instead of a loading frame that only Retry
// or teardown could clear. The same exclusion class the Composer's
// ownPendingSend and the pending projection's isOptimistic already carry.
test("a born-canceled send does not hold the cold-start skeleton", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  // A turn/start row a Stop canceled before dispatch - born-canceled, never
  // sent, exactly the shape the durable cancel writes.
  await storage.enqueueIntent({
    targetRef: "ref_a",
    threadId: "thread_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "stopped before it sent" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "stopped before it sent" }] },
  });
  await storage.cancelUnattempted("ref_a");

  const pending = renderHook(() => usePendingTurnEntries("ref_a", "send"));
  const coldStart = renderHook(() => useColdStartSkeleton("ref_a", threadsStore.getState().threads.get("ref_a")));
  await flushPendingTurnsProjectionForTests();

  // The canceled row stays visible where its Retry affordance lives (the
  // pending stack's durable rows) - the exclusion lives in the skeleton's
  // predicate, not in the projection.
  expect(pending.result.current).toEqual([expect.objectContaining({ state: "canceled" })]);
  // ... but a turn that provably never sent does not mean a turn is coming:
  expect(coldStart.result.current).toBe(false);
});

test("a stale history frame keeps a replayed steer's accepted copy", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect();
  let replayReceipt!: () => void;
  const receiptGate = new Promise<void>((resolve) => {
    replayReceipt = resolve;
  });
  fake.on("turn/steer", async (params) => {
    await receiptGate;
    return {
      receipt: {
        clientMutationId: params.clientMutationId,
        disposition: "replayed",
        threadId: "thread_a",
        projectionState: "pending",
      },
    };
  });
  const pending = renderHook(() => usePendingTurnEntries("ref_a", "steer"));

  await act(async () => {
    await threadsStore.getState().steer("ref_a", "patient steer");
  });
  await flushPendingTurnsProjectionForTests();

  const mutationId = pending.result.current[0]?.id;
  expect(mutationId).toBeDefined();
  if (!mutationId) return;
  const settleReceipt = storage.settleReceipt.bind(storage);
  let signalReceiptSettled!: () => void;
  const receiptSettled = new Promise<void>((resolve) => {
    signalReceiptSettled = resolve;
  });
  vi.spyOn(storage, "settleReceipt").mockImplementation(async (clientMutationId, projectionState) => {
    const settled = await settleReceipt(clientMutationId, projectionState);
    if (clientMutationId === mutationId) signalReceiptSettled();
    return settled;
  });
  await act(async () => {
    replayReceipt();
    await receiptSettled;
    await refreshPendingTurnsProjection("ref_a");
  });
  expect(await storage.listOutbox("ref_a")).toEqual([]);
  expect(pending.result.current).toEqual([
    expect.objectContaining({
      method: "steer",
      state: "accepted",
      text: "patient steer",
      source: "optimistic",
    }),
  ]);

  act(() => {
    fake.emitNotification({
      method: "history/updated",
      params: {
        threadId: "thread_a",
        ref: "ref_a",
        bootGeneration: "1",
        epoch: 0,
        snapshot: { incarnation: "inc_a", length: 1 },
        items: [
          {
            type: "steering",
            id: "item_steer_1",
            turnId: "turn_1",
            text: "patient steer",
            source: "user",
            clientMutationId: pending.result.current[0]?.id,
          },
        ],
      },
    });
  });
  await act(async () => {
    await refreshPendingTurnsProjection("ref_a");
  });
  // The stale frame is ignored by the history reducer, so it must not settle
  // the only copy of the message. A visible transcript item is the proof the
  // projection waits for.
  expect(await storage.getOptimistic(mutationId)).toBeDefined();
  expect(pending.result.current).toEqual([
    expect.objectContaining({ method: "steer", state: "accepted", text: "patient steer" }),
  ]);
});

test("first-frame state derives from the identified active turn and needs no confirmation timer", async () => {
  // A plain connect() response carries no snapshot, so hydrateThread takes
  // its legacy branch, which never derives runningTurnId (only the versioned
  // branch's runningTurn() helper does) - awaitingFirstFrameSend reads
  // runningTurnId (reducer.ts's model comment: the live-tracked field), so
  // this fixture needs the versioned read path to seed it from
  // evener.activeTurnId, exactly as a real read would.
  const fake = new FakeClient("ready");
  fake.on(
    "thread/read",
    (): ThreadReadResponse => ({
      thread: thread({
        turns: [
          {
            id: "turn_1",
            status: "inProgress",
            itemsView: "full",
            items: [
              {
                id: "user_1",
                turnId: "turn_1",
                type: "userMessage",
                text: "hello",
                clientMutationId: "mutation_1",
              },
            ],
          },
        ],
      }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
    }),
  );
  connectionStore.getState().connect(fake);
  await threadsStore.getState().ensureThread("ref_a");
  const awaiting = renderHook(() => useAwaitingFirstFrameSend("ref_a"));
  expect(awaiting.result.current).toBe(true);
});

test("an authoritative assistant frame retires first-frame state by model identity", async () => {
  await connect({
    turns: [
      {
        id: "turn_1",
        status: "inProgress",
        itemsView: "full",
        items: [
          {
            id: "user_1",
            turnId: "turn_1",
            type: "userMessage",
            text: "hello",
            clientMutationId: "mutation_1",
          },
          { id: "assistant_1", turnId: "turn_1", type: "agentMessage", text: "working" },
        ],
      },
    ],
  });
  const awaiting = renderHook(() => useAwaitingFirstFrameSend("ref_a"));
  expect(awaiting.result.current).toBe(false);
});

// --- The activation-time view of the outbox owner ---------------------------
//
// continueTurn rechecks synchronously at activation through the shared Retry
// gate: the same projected entries a render holds, read from the stores as they
// are now. The render's disabled state is a projection; this is the live answer.

// Allocates a REAL durable outbox row through the same storage adapter the
// runtime uses: the `clientMutationId` comes from the adapter, never a
// literal. The returned identity is the one the projection publishes.
async function allocatePendingRow(
  storage: MutationOutboxIndexedDB,
  opts: { method?: "turn/start" | "turn/queue"; foreign?: boolean; canceled?: boolean } = {},
): Promise<MutationOutboxRecord> {
  const method = opts.method ?? "turn/start";
  if (opts.foreign) setMutationClientIdentityForTests("another-tab");
  let record: MutationOutboxRecord;
  try {
    record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method,
      payload: { ref: "ref_a", input: [{ type: "text", text: "pending" }] },
      attachments: [],
      optimisticDisplay: { method, input: [{ type: "text", text: "pending" }] },
    });
  } finally {
    if (opts.foreign) setMutationClientIdentityForTests(undefined);
  }
  if (opts.canceled) await storage.cancelUnattempted("ref_a");
  await refreshPendingTurnsProjection("ref_a");
  return record;
}

test("the activation-time pending read follows rows published after the last render snapshot", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  const pending = renderHook(() => usePendingTurnEntries("ref_a"));
  await flushPendingTurnsProjectionForTests();
  expect(ownPendingTurnInput(pendingTurnEntries("ref_a"))).toBe(false);
  const captured = pending.result.current;

  let row!: MutationOutboxRecord;
  await act(async () => {
    row = await allocatePendingRow(storage);
  });
  // The render snapshot the action was drawn from is unchanged, while the
  // activation read sees the durable row and its identity.
  expect(captured).toEqual([]);
  expect(ownPendingTurnInput(pendingTurnEntries("ref_a"))).toBe(true);
  expect(pending.result.current.map((entry) => entry.id)).toContain(row.clientMutationId);
});

test.each([
  ["an own unresolved send", { method: "turn/start" }, true],
  ["an own unresolved queue", { method: "turn/queue" }, true],
  ["a foreign send", { method: "turn/start", foreign: true }, false],
  ["a canceled own send", { method: "turn/start", canceled: true }, false],
] as const)("%s reads the live projection", async (_case, opts, expected) => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  await flushPendingTurnsProjectionForTests();
  let row!: MutationOutboxRecord;
  await act(async () => {
    row = await allocatePendingRow(storage, opts);
  });
  expect(pendingTurnEntries("ref_a").map((entry) => entry.id)).toContain(row.clientMutationId);
  expect(ownPendingTurnInput(pendingTurnEntries("ref_a"))).toBe(expected);
});

test("the activation-time pending read clears once the durable row settles", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  const record = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: [{ type: "text", text: "pending" }] },
    attachments: [],
    optimisticDisplay: { method: "turn/start", input: [{ type: "text", text: "pending" }] },
  });
  await refreshPendingTurnsProjection("ref_a");
  expect(ownPendingTurnInput(pendingTurnEntries("ref_a"))).toBe(true);

  await storage.settleApplied(record.clientMutationId);
  await refreshPendingTurnsProjection("ref_a");
  expect(ownPendingTurnInput(pendingTurnEntries("ref_a"))).toBe(false);
});

test("useRetryPendingState stays unloaded until the ref's durable read resolves", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  await flushPendingTurnsProjectionForTests();

  const reads = holdStoreReads("recovery", { first: true });
  const pending = renderHook(() => useRetryPendingState("ref_a"));
  try {
    await reads.reached;
    // Unknown, not empty.
    expect(pending.result.current).toEqual({ loaded: false, unresolved: false });
  } finally {
    reads.restore();
    await act(async () => {
      reads.release();
    });
  }
  await flushPendingTurnsProjectionForTests();
  expect(pending.result.current).toEqual({ loaded: true, unresolved: false });
});

test("useRetryPendingState reports own unresolved input when loaded", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  await connect();
  const pending = renderHook(() => useRetryPendingState("ref_a"));
  await flushPendingTurnsProjectionForTests();
  expect(pending.result.current).toEqual({ loaded: true, unresolved: false });

  await act(async () => {
    await allocatePendingRow(storage);
  });
  expect(pending.result.current).toEqual({ loaded: true, unresolved: true });
});

// A carried consumed row must not change the snapshot identity on a plain
// re-read: useSyncExternalStore compares with Object.is, so a fresh array per
// call rerenders forever. The row has to actually exist for that to be under
// test, so this consumes a real queue entry first.
test("usePendingMessages keeps one snapshot while a carried row exists", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = await connect({
    evener: {
      ...thread().evener,
      mutationStateAuthoritative: true,
      queue: { revision: 1, depth: 1, ids: ["q1"], clientMutationIds: ["m9"], texts: ["queued elsewhere"] },
    },
  });
  expect(consumedQueueEntriesFor("ref_a")).toHaveLength(0);
  fake.emitNotification({
    method: "thread/queueChanged",
    params: {
      threadId: "thread_a",
      ref: "ref_a",
      queue: { revision: 2, depth: 0, ids: [] },
      consumedClientMutationIds: ["m9"],
    },
  } as never);
  await flushPendingTurnsProjectionForTests();
  expect(consumedQueueEntriesFor("ref_a")).toHaveLength(1);

  const pending = renderHook(() => usePendingMessages("ref_a"));
  const first = pending.result.current;
  expect(pending.result.current).toBe(first);
  expect(consumedQueueEntriesFor("ref_a")).toBe(consumedQueueEntriesFor("ref_a"));
});

test("usePendingMessages shows a staged Blob preview URL until the row leaves the projection", async () => {
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  // Hold the dispatch: the row must stay in the outbox while its preview shows.
  const fake = await connect();
  fake.on("turn/start", () => new Promise<never>(() => undefined));
  const originalCreate = URL.createObjectURL;
  const originalRevoke = URL.revokeObjectURL;
  const createObjectURL = vi.fn(() => "blob:preview-1");
  const revokeObjectURL = vi.fn();
  URL.createObjectURL = createObjectURL as typeof URL.createObjectURL;
  URL.revokeObjectURL = revokeObjectURL as typeof URL.revokeObjectURL;
  try {
    const record = await storage.enqueueIntent({
      targetRef: "ref_a",
      method: "turn/start",
      payload: {
        ref: "ref_a",
        input: [
          { type: "text", text: "look at this" },
          {
            type: "image",
            mediaType: "image/png",
            name: "pic.png",
            metadata: { marker: "1", attachmentRefId: "image-1", contentSha: "sha-image", size: "3" },
          },
        ],
      },
      attachments: [
        {
          presentationId: "image-1",
          marker: 1,
          name: "pic.png",
          mediaType: "image/png",
          size: 3,
          contentSha: "sha-image",
          blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
        },
      ],
      optimisticDisplay: {
        method: "turn/start",
        input: [
          { type: "text", text: "look at this" },
          { type: "image", mediaType: "image/png", name: "pic.png", metadata: { marker: "1" } },
        ],
      },
    });
    const pending = renderHook(() => usePendingMessages("ref_a"));
    await act(async () => {
      await refreshPendingTurnsProjection("ref_a");
    });

    expect(pending.result.current.map((row) => row.images)).toEqual([
      [{ src: "blob:preview-1", name: "pic.png", attachmentRefId: "image-1", contentSha: "sha-image" }],
    ]);
    expect(createObjectURL).toHaveBeenCalledTimes(1);
    expect(revokeObjectURL).not.toHaveBeenCalled();

    await act(async () => {
      await storage.settleReceipt(record.clientMutationId, "reflected");
      await refreshPendingTurnsProjection("ref_a");
    });
    expect(pending.result.current).toEqual([]);
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:preview-1");
  } finally {
    URL.createObjectURL = originalCreate;
    URL.revokeObjectURL = originalRevoke;
  }
});
