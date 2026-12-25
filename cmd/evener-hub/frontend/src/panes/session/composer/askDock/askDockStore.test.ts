// @vitest-environment node

import type {
  AnyNotification,
  AskBatch,
  Thread,
  ThreadHistoryItemsFetchResponse,
  ThreadReadResponse,
} from "@evener/appwire-client";
import { hydrateThread, WireError } from "@evener/appwire-client";
import { askUserArgs } from "@evener/appwire-client/testing/askUserFixtures";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { appliedReceipt } from "../../../../mutationReceiptTestUtils";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import {
  outlineHydratorFor,
  resetOutlineTranscriptSyncForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "../../../../stores/outlineTranscriptSync";
import {
  acquireBackgroundThread,
  editQueuedMutation,
  putThreadModel,
  readMutationPersistence,
  removeQueuedMutation,
  resetThreadsStoreForTests,
  retryBlockedMutation,
  setMutationStorageForTests,
  threadsStore,
} from "../../../../stores/threads";
import { MemoryTranscriptCachePort } from "../../../../stores/transcriptCachePort";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../../threadTestUtils";
import { recoveryComposerDraft } from "../recovery/recoveryDraft";
import { askDockStore, resetAskDockStoreForTests } from "./askDockStore";
import { ackAskUserCall, askPendingStatusChanged, ONE_QUESTION } from "./askDockTestUtils";

// --- fixtures (mirrors stores/threads.test.ts's own harness) -------------

function testThread(ref: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: "test",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

function readResponse(ref: string): ThreadReadResponse {
  // Establishes the versioned-history baseline (bootGeneration/epoch/
  // snapshot.incarnation) every history/updated push in this file's fixtures
  // carries ("1"/1/"inc-1"): a read that omits `snapshot` hydrates a
  // pre-v6, unversioned model instead, and the first live push then reads as
  // an incarnation CHANGE from the (unset) baseline — classifySignal calls
  // that "invalidate", not "apply", so the pushed item never merges and no
  // batch is ever seen.
  return { thread: testThread(ref), bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 0 } };
}

const TWO_QUESTIONS = [
  { header: "First", question: "q1", options: [{ label: "a", description: "b" }] },
  { header: "Second", question: "q2", options: [{ label: "c", description: "d" }] },
];

const THREE_QUESTIONS = [
  ...TWO_QUESTIONS,
  { header: "Third", question: "q3", options: [{ label: "e", description: "f" }] },
];

const MULTI_THEN_SINGLE = [
  {
    header: "Pick",
    question: "q1",
    multi_select: true,
    options: [
      { label: "a", description: "b" },
      { label: "c", description: "d" },
    ],
  },
  { header: "Second", question: "q2", options: [{ label: "e", description: "f" }] },
];

// startTurn emits turn/started - every item/started|completed notification
// below requires its turn to already exist in the model
// (reducer.ts's resolveInsertTurnId), exactly like the real wire: a turn
// always starts before any of its items do. Each distinct turnId used by a
// test must be started exactly once.
function startTurn(fake: FakeClient, ref: string, turnId: string): void {
  fake.emitNotification({
    method: "history/updated",
    params: {
      threadId: `thr_${ref}`,
      ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      turns: [{ id: turnId, status: "inProgress", itemsView: "" }],
    },
  });
}

function userMessageNotification(ref: string, turnId: string, itemId: string, text: string): AnyNotification {
  return {
    method: "history/updated",
    params: {
      threadId: `thr_${ref}`,
      ref,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      items: [{ type: "userMessage", id: itemId, turnId, text, status: "completed" }],
    },
  };
}

// ackAskUserCallWith is askDockTestUtils's ackAskUserCall with a
// parameterized question set, generalized for the multi-question batches the
// kata-99yf active-tab tests need.
function ackAskUserCallWith(
  fake: FakeClient,
  ref: string,
  turnId: string,
  itemId: string,
  callId: string,
  questions: readonly unknown[],
): void {
  for (const status of ["inProgress", "completed"] as const) {
    fake.emitNotification({
      method: "history/updated",
      params: {
        threadId: `thr_${ref}`,
        ref,
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc-1", length: 1 },
        items: [
          {
            type: "commandExecution",
            id: itemId,
            turnId,
            toolName: "ask_user",
            callId,
            status,
            argumentsJson: askUserArgs(questions),
          },
        ],
      },
    });
  }
  fake.emitNotification(askPendingStatusChanged(ref));
}

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  // The ordinary entry route names its origin client from `location.origin` and
  // keys transcript storage by `IDBKeyRange`; this suite runs under the node
  // environment, which has neither browser global.
  globalThis.IDBKeyRange = IDBKeyRange;
  globalThis.location = { origin: "http://localhost:3000" } as Location;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetAskDockStoreForTests();
});

describe("reconciliation from the live ThreadModel", () => {
  test("hydrating a thread with a live, unresolved ask_user call populates one batch", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => ({
      thread: {
        ...testThread("ref_a", {
          evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: { revision: 0 }, askPending: true },
        }),
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "full",
            items: [
              {
                type: "commandExecution",
                id: "item_1",
                turnId: "turn_1",
                toolName: "ask_user",
                callId: "call_1",
                status: "completed",
                argumentsJson: askUserArgs(ONE_QUESTION),
              },
            ],
          },
        ],
      },
    }));

    await threadsStore.getState().ensureThread("ref_a");

    const refState = askDockStore.getState().byRef.get("ref_a");
    expect(refState?.batches).toHaveLength(1);
    expect(refState?.batches[0]?.questions.map((q) => q.header)).toEqual(["Deploy?"]);
  });

  test("a live ask_user ack (item/started then item/completed) adds a fresh batch", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    expect(askDockStore.getState().byRef.get("ref_a")).toBeUndefined();

    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");

    const refState = askDockStore.getState().byRef.get("ref_a");
    expect(refState?.batches).toHaveLength(1);
    expect(refState?.batches[0]?.questions.map((q) => q.key)).toEqual(["call_1:0"]);
  });

  test("a second ask_user ack with no reply in between merges into the same open batch", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");

    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2");

    const refState = askDockStore.getState().byRef.get("ref_a");
    expect(refState?.batches).toHaveLength(1);
    expect(refState?.batches[0]?.questions.map((q) => q.key)).toEqual(["call_1:0", "call_2:0"]);
  });

  test("a foreign user message resolves an open (not-sending) batch entirely", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
    expect(askDockStore.getState().byRef.get("ref_a")?.batches).toHaveLength(1);

    startTurn(fake, "ref_a", "turn_2");
    fake.emitNotification(userMessageNotification("ref_a", "turn_2", "item_2", "[answers]\n1. [Deploy?] -> skip"));

    expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]);
  });
});

describe("setAnswer / setNote", () => {
  test("setAnswer records a resolution for a ref+key, independent of other keys", () => {
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "skip" });
    askDockStore.setAnswer("ref_a", "call_2:0", { kind: "free", text: "hi" });
    expect(askDockStore.getState().byRef.get("ref_a")?.answers).toEqual({
      "call_1:0": { resolution: { kind: "skip" }, note: "" },
      "call_2:0": { resolution: { kind: "free", text: "hi" }, note: "" },
    });
  });

  test("setNote preserves the existing resolution for that key", () => {
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "skip" });
    askDockStore.setNote("ref_a", "call_1:0", "please confirm");
    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toEqual({
      resolution: { kind: "skip" },
      note: "please confirm",
    });
  });

  test("setAnswer preserves an existing note for that key", () => {
    askDockStore.setNote("ref_a", "call_1:0", "will revisit");
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "skip" });
    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toEqual({
      resolution: { kind: "skip" },
      note: "will revisit",
    });
  });
});

describe("sendBatch", () => {
  async function setupOneBatch(fake: FakeClient): Promise<string> {
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
    const batchId = askDockStore.getState().byRef.get("ref_a")?.batches[0]?.id;
    if (!batchId) throw new Error("test setup: expected one batch to exist");
    return batchId;
  }

  test("composes the batch's answers verbatim and sends through the plain send() path", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupOneBatch(fake);
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "option", labels: ["Yes"] });
    fake.on("turn/start", () => new Promise(() => {}));

    const outcome = await askDockStore.sendBatch("ref_a", batchId);

    expect(outcome).toEqual({ outcome: "sent" });
    const [record] = (await readMutationPersistence("ref_a")).outbox;
    expect(record?.payload).toMatchObject({
      ref: "ref_a",
      input: [{ type: "text", text: '[answers]\n1. [Deploy?] → "Yes"' }],
    });
  });

  test("an unresolved question composes as skipped, matching the ordinary composer's own send path", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupOneBatch(fake);
    fake.on("turn/start", () => new Promise(() => {}));

    await askDockStore.sendBatch("ref_a", batchId);

    const [record] = (await readMutationPersistence("ref_a")).outbox;
    expect(record?.payload).toMatchObject({
      ref: "ref_a",
      input: [{ type: "text", text: "[answers]\n1. [Deploy?] → skipped (no answer)" }],
    });
  });

  test("clears that batch's answers once it settles successfully", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupOneBatch(fake);
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "skip" });
    fake.on("turn/start", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thread_a"),
      turn: { id: "turn_2", status: "inProgress", itemsView: "" },
    }));

    await askDockStore.sendBatch("ref_a", batchId);

    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toBeUndefined();
  });

  test("a later ask_user ack after a SUCCESSFUL send also never resurrects the already-settled question", async () => {
    // The settled call's own ask_user item never changes status in the
    // transcript either (no test double here simulates the eventual
    // userMessage echo) - the same permanent exclusion that protects the
    // Conflict path must also cover the plain success path, since both
    // route through the same removeBatch.
    const fake = connectReadyFakeClient();
    const batchId = await setupOneBatch(fake);
    fake.on("turn/start", (params) => ({
      receipt: appliedReceipt(params.clientMutationId, "thread_a"),
      turn: { id: "turn_2", status: "inProgress", itemsView: "" },
    }));
    await askDockStore.sendBatch("ref_a", batchId);
    expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]);

    startTurn(fake, "ref_a", "turn_3");
    ackAskUserCall(fake, "ref_a", "turn_3", "item_3", "call_3");

    const refState = askDockStore.getState().byRef.get("ref_a");
    expect(refState?.batches).toHaveLength(1);
    expect(refState?.batches[0]?.questions.map((q) => q.key)).toEqual(["call_3:0"]);
  });

  test("is a no-op (never calls turn/start) when the batch no longer exists - already resolved elsewhere", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupOneBatch(fake);
    startTurn(fake, "ref_a", "turn_2");
    fake.emitNotification(userMessageNotification("ref_a", "turn_2", "item_2", "[answers]..."));
    expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]);

    const outcome = await askDockStore.sendBatch("ref_a", batchId);

    expect(outcome).toEqual({ outcome: "stale" });
    expect(fake.calls.some((c) => c.method === "turn/start")).toBe(false);
  });
});

describe("active tab (kata 99yf)", () => {
  // setupBatch hydrates one batch holding `questions` and returns its id.
  async function setupBatch(fake: FakeClient, questions: Array<Record<string, unknown>>): Promise<string> {
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", questions);
    const batchId = askDockStore.getState().byRef.get("ref_a")?.batches[0]?.id;
    if (!batchId) throw new Error("test setup: expected one batch to exist");
    return batchId;
  }

  function activeFor(batchId: string): string | undefined {
    return askDockStore.getState().byRef.get("ref_a")?.active[batchId];
  }

  test("setActive records the visible question and rejects keys outside the batch", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, TWO_QUESTIONS);

    askDockStore.setActive("ref_a", batchId, "call_1:1");
    expect(activeFor(batchId)).toBe("call_1:1");

    askDockStore.setActive("ref_a", batchId, "call_1:99");
    expect(activeFor(batchId)).toBe("call_1:1");

    askDockStore.setActive("ref_a", "ask-batch-999", "call_1:0");
    expect(activeFor("ask-batch-999")).toBeUndefined();
  });

  test("a one-click single-select answer auto-advances to the next unanswered question", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, TWO_QUESTIONS);

    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "option", labels: ["a"] });
    expect(activeFor(batchId)).toBe("call_1:1");

    // Once nothing unanswered remains the reader stays put (and a skip is
    // itself a one-click resolution that would advance if there were
    // anywhere to go).
    askDockStore.setAnswer("ref_a", "call_1:1", { kind: "skip" });
    expect(activeFor(batchId)).toBe("call_1:1");
  });

  test("auto-advance wraps to an earlier unanswered question", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, THREE_QUESTIONS);

    askDockStore.setActive("ref_a", batchId, "call_1:2");
    askDockStore.setAnswer("ref_a", "call_1:2", { kind: "fallback" });
    expect(activeFor(batchId)).toBe("call_1:0");
  });

  test("multi-select, free-text, and let-evener-decide answers never auto-advance", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, MULTI_THEN_SINGLE);

    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "option", labels: ["a"] });
    expect(activeFor(batchId)).toBeUndefined();

    askDockStore.setAnswer("ref_a", "call_1:1", { kind: "free", text: "x" });
    expect(activeFor(batchId)).toBeUndefined();

    askDockStore.setAnswer("ref_a", "call_1:1", { kind: "decide", leaning: "" });
    expect(activeFor(batchId)).toBeUndefined();
  });

  test("answering a question that is not the visible tab does not move the active tab", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, TWO_QUESTIONS);

    askDockStore.setActive("ref_a", batchId, "call_1:1");
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "option", labels: ["a"] });
    expect(activeFor(batchId)).toBe("call_1:1");
  });

  test("the active entry is pruned when its batch is sent", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, TWO_QUESTIONS);
    askDockStore.setActive("ref_a", batchId, "call_1:1");
    fake.on("turn/start", () => new Promise(() => {}));

    await askDockStore.sendBatch("ref_a", batchId);

    expect(activeFor(batchId)).toBeUndefined();
  });

  test("the active entry is pruned when its batch resolves elsewhere", async () => {
    const fake = connectReadyFakeClient();
    const batchId = await setupBatch(fake, TWO_QUESTIONS);
    askDockStore.setActive("ref_a", batchId, "call_1:1");

    startTurn(fake, "ref_a", "turn_2");
    fake.emitNotification(userMessageNotification("ref_a", "turn_2", "item_2", "[answers]..."));

    expect(askDockStore.getState().byRef.get("ref_a")?.batches ?? []).toEqual([]);
    expect(activeFor(batchId)).toBeUndefined();
  });
});

// --- recommended default seeding (ask-dialog UX rework) -------------------
//
// A question whose options include a recommended one starts ANSWERED with
// that option - the reader edits a pre-selected default instead of building
// every answer from nothing (and the multi-question footer can require a
// walk through every question before Send, since every one of them already
// has a real answer). Seeding happens at reconcile time and only fills
// keys with NO existing entry, so it never clobbers an in-progress answer
// or re-seeds one the reader deliberately cleared.

const RECOMMENDED_QUESTION = [
  {
    header: "Design",
    question: "Approve?",
    options: [
      { label: "Approve", description: "go", recommended: true },
      { label: "Revise", description: "change" },
    ],
  },
];

const RECOMMENDED_MULTI = [
  {
    header: "Pick",
    question: "Which?",
    multi_select: true,
    options: [
      { label: "a", description: "b", recommended: true },
      { label: "c", description: "d" },
    ],
  },
];

describe("recommended default seeding", () => {
  test("a question with a recommended option starts with that option as its answer", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", RECOMMENDED_QUESTION);

    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toEqual({
      resolution: { kind: "option", labels: ["Approve"] },
      note: "",
    });
  });

  test("a multi_select question pre-checks its recommended option", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", RECOMMENDED_MULTI);

    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toEqual({
      resolution: { kind: "option", labels: ["a"] },
      note: "",
    });
  });

  test("a question with no recommended option starts unanswered", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", ONE_QUESTION);

    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toBeUndefined();
  });

  test("a late-arriving question seeds its own default without clobbering an in-progress answer", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", ONE_QUESTION);
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "free", text: "partial" });

    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_2", "call_2", RECOMMENDED_QUESTION);

    const answers = askDockStore.getState().byRef.get("ref_a")?.answers;
    expect(answers?.["call_1:0"]).toEqual({ resolution: { kind: "free", text: "partial" }, note: "" });
    expect(answers?.["call_2:0"]).toEqual({ resolution: { kind: "option", labels: ["Approve"] }, note: "" });
  });

  test("a deliberately cleared answer is not reseeded on the next reconcile", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", RECOMMENDED_QUESTION);
    askDockStore.setAnswer("ref_a", "call_1:0", null);

    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_2", "call_2", ONE_QUESTION);

    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]).toEqual({
      resolution: null,
      note: "",
    });
  });

  test("a seeded default composes into the [answers] reply exactly like a picked option", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCallWith(fake, "ref_a", "turn_1", "item_1", "call_1", RECOMMENDED_QUESTION);
    const batchId = askDockStore.getState().byRef.get("ref_a")?.batches[0]?.id;
    if (!batchId) throw new Error("test setup: expected one batch to exist");
    fake.on("turn/start", () => new Promise(() => {}));

    const outcome = await askDockStore.sendBatch("ref_a", batchId);

    expect(outcome).toEqual({ outcome: "sent" });
    const [record] = (await readMutationPersistence("ref_a")).outbox;
    expect(record?.payload).toMatchObject({
      ref: "ref_a",
      input: [{ type: "text", text: '[answers]\n1. [Design] → "Approve"' }],
    });
  });
});

describe("an answer taken back from the outbox", () => {
  // Answers the one live question. Its session's messages wait and nothing
  // leaves the outbox, unless `answered` says how the hub takes them.
  async function answerThatWaits(answered?: (params: { clientMutationId: string }) => unknown) {
    const storage = new MutationOutboxIndexedDB();
    setMutationStorageForTests(storage);
    const line = vi.spyOn(storage, "nextDispatchable");
    if (answered === undefined) line.mockResolvedValue(undefined);
    const fake = connectReadyFakeClient();
    if (answered !== undefined) fake.on("turn/start", (params) => answered(params as never) as never);
    // Retry acts only on a session whose read settles its messages.
    fake.on("thread/read", () => {
      const response = readResponse("ref_a");
      return {
        ...response,
        thread: { ...response.thread, evener: { ...response.thread.evener, mutationStateAuthoritative: true } },
      };
    });
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
    askDockStore.setAnswer("ref_a", "call_1:0", { kind: "option", labels: ["Yes"] });
    const batches = () => askDockStore.getState().byRef.get("ref_a")?.batches ?? [];
    expect(await askDockStore.sendBatch("ref_a", batches()[0]?.id ?? "")).toEqual({ outcome: "sent" });
    expect(batches()).toEqual([]);
    const row = async () => {
      const [record] = (await readMutationPersistence("ref_a")).outbox.filter((r) => r.method === "turn/start");
      if (!record) throw new Error("no waiting answer");
      return record;
    };
    return { fake, storage, batches, row, line };
  }
  const offered = (batches: AskBatch[]) => batches.flatMap((batch) => batch.questions.map((question) => question.key));

  test.each([
    ["Edit", editQueuedMutation],
    ["Remove", removeQueuedMutation],
  ])("%s offers the question again with its answer", async (_name, takeBack) => {
    const { batches, row } = await answerThatWaits();
    expect(await takeBack((await row()).clientMutationId, "ref_a")).toBeTruthy();
    expect(offered(batches())).toEqual(["call_1:0"]);
    expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]?.resolution).toEqual({
      kind: "option",
      labels: ["Yes"],
    });
  });

  test("a Stop keeps it as the answer, and removing what its Retry queued offers the question again", async () => {
    const { storage, batches, row } = await answerThatWaits();
    await storage.cancelUnattempted("ref_a");
    const held = await row();
    expect(held.state).toBe("canceled");
    expect(batches()).toEqual([]);
    await retryBlockedMutation(held.clientMutationId);
    const retried = await row();
    expect(retried.clientMutationId).not.toBe(held.clientMutationId);
    expect(batches()).toEqual([]);
    expect(await removeQueuedMutation(retried.clientMutationId, "ref_a")).toBe(true);
    expect(offered(batches())).toEqual(["call_1:0"]);
  });

  test("one that may have gone out stays the answer", async () => {
    const { storage, batches, row } = await answerThatWaits();
    const { clientMutationId } = await row();
    await storage.markAttempted(clientMutationId);
    await storage.markUnknown(clientMutationId, "blockedUnknown", { onlyAttempted: true });
    expect(await removeQueuedMutation(clientMutationId, "ref_a")).toBe(true);
    expect(batches()).toEqual([]);
  });

  /** The hub's answer to a turn/start it refuses for good. */
  function refusal(params: { clientMutationId: string }, cause?: string) {
    return new WireError("refused", -32011, {
      evenerErrorInfo: "conflict",
      clientMutationId: params.clientMutationId,
      mutationOutcome: "notAccepted",
      retryDisposition: "none",
      ...(cause === undefined ? {} : { cause }),
    });
  }
  const refusedIds = async () =>
    (await readMutationPersistence("ref_a")).recovery.map((record) => record.clientMutationId);

  test.each([undefined, "journaledRejection"])(
    "a refusal for good (cause %s) offers the question again, and each answer goes out once",
    async (cause) => {
      const sent: string[] = [];
      const { batches } = await answerThatWaits((params) => {
        sent.push(params.clientMutationId);
        if (sent.length === 1) throw refusal(params, cause);
        return { receipt: appliedReceipt(params.clientMutationId, "thr_ref_a") };
      });
      await vi.waitFor(() => expect(offered(batches())).toEqual(["call_1:0"]));
      expect(askDockStore.getState().byRef.get("ref_a")?.answers["call_1:0"]?.resolution).toEqual({
        kind: "option",
        labels: ["Yes"],
      });
      expect(await askDockStore.sendBatch("ref_a", batches()[0]?.id ?? "")).toEqual({ outcome: "sent" });
      await vi.waitFor(async () => {
        expect(sent).toHaveLength(2);
        expect((await readMutationPersistence("ref_a")).outbox).toEqual([]);
      });
      expect(new Set(sent).size).toBe(2);
      expect(await refusedIds()).toEqual([sent[0]]);
      expect(batches()).toEqual([]);
    },
  );

  test("a refusal stays the answer while an earlier attempt may have landed", async () => {
    const { fake, storage, batches, row, line } = await answerThatWaits();
    const { clientMutationId } = await row();
    await storage.markAttempted(clientMutationId);
    fake.on("turn/start", (params) => {
      throw refusal(params as { clientMutationId: string });
    });
    line.mockRestore();
    await threadsStore.getState().send("ref_a", "next");
    await vi.waitFor(async () => expect(await refusedIds()).toContain(clientMutationId));
    expect(batches()).toEqual([]);
  });

  test("a refusal does not bring back a question that somebody else answered, and keeps the words for a message", async () => {
    const { batches } = await answerThatWaits((params) => {
      putThreadModel("ref_a", hydrateThread(readResponse("ref_a"), "ref_a", Date.now()));
      throw refusal(params);
    });
    await vi.waitFor(async () => expect(await refusedIds()).toHaveLength(1));
    expect(batches()).toEqual([]);
    const { recovery } = await readMutationPersistence("ref_a");
    expect(recovery.map((record) => recoveryComposerDraft(record).text)).toEqual(['1. [Deploy?] → "Yes"']);
  });
});

// A pending set can be REPLACED atomically: a snapshot resync (reconnect,
// pane reopen) can land a model where the previously pending ask was
// answered by another client AND a new ask is pending, in one reconcile.
// Batch ids are disjoint, but the set never reads empty - so an
// empty-only greeting reset would leave the new questions treated as
// already-announced: no focus activation, no new-content pill (roborev PR
// #854). Same-set additions (a sibling batch while one is sending) must
// NOT re-arm - that no-steal contract stands.
describe("activation epochs", () => {
  function pendingModel(ref: string, items: Array<Record<string, unknown>>) {
    const thread = testThread(ref, {
      // A resync's snapshot is the wire's own source for askPending
      // (deriveAskQuestions.ts); this fixture's item shapes always carry a
      // live, unresolved ask_user call in the pending case's own set.
      evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 }, askPending: true },
      turns: [{ id: "turn_1", status: "completed", itemsView: "full", items } as never],
    });
    return hydrateThread({ thread } as ThreadReadResponse, ref, Date.now());
  }

  function askItem(id: string, callId: string): Record<string, unknown> {
    return {
      type: "commandExecution",
      id,
      turnId: "turn_1",
      toolName: "ask_user",
      callId,
      status: "completed",
      argumentsJson: askUserArgs(ONE_QUESTION),
    };
  }
  function userItem(id: string): Record<string, unknown> {
    return { type: "userMessage", id, turnId: "turn_1", text: "reply", status: "completed" };
  }

  test("opening the first pane picks up a question already loaded by Live", async () => {
    vi.resetModules();
    const warm = await import("../../../../stores/threads");
    warm.putThreadModel("ref_a", pendingModel("ref_a", [askItem("item_1", "call_1")]));
    const { askDockStore: dock } = await import("./askDockStore");
    expect(dock.getState().byRef.get("ref_a")?.batches[0]?.questions[0]?.callId).toBe("call_1");
  });

  test("an atomic snapshot replacement of the pending set re-arms the greeting and bumps the epoch", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");

    const before = askDockStore.getState().byRef.get("ref_a");
    expect(before?.batches).toHaveLength(1);
    const firstEpoch = before?.activationEpoch;
    askDockStore.markPendingGreeted("ref_a");
    expect(askDockStore.getState().byRef.get("ref_a")?.pendingGreeted).toBe(true);

    // One snapshot: call_1's ask answered (user message after it), a NEW
    // ask pending after that message - one reconcile swaps the batch set.
    putThreadModel(
      "ref_a",
      pendingModel("ref_a", [userItem("u1"), askItem("item_1", "call_1"), userItem("u2"), askItem("item_2", "call_2")]),
    );

    const after = askDockStore.getState().byRef.get("ref_a");
    expect(after?.batches).toHaveLength(1);
    expect(after?.batches[0]?.questions[0]?.callId).toBe("call_2");
    expect(after?.pendingGreeted).toBe(false);
    expect(after?.activationEpoch).toBe((firstEpoch ?? 0) + 1);
  });

  test("a same-set addition keeps the greeting and the epoch", async () => {
    const fake = connectReadyFakeClient();
    fake.on("thread/read", () => readResponse("ref_a"));
    await threadsStore.getState().ensureThread("ref_a");
    startTurn(fake, "ref_a", "turn_1");
    ackAskUserCall(fake, "ref_a", "turn_1", "item_1", "call_1");
    askDockStore.markPendingGreeted("ref_a");
    const epoch = askDockStore.getState().byRef.get("ref_a")?.activationEpoch;

    // A second ask_user call joins the SAME pending set (no user message
    // between them) - an addition, not a replacement.
    ackAskUserCall(fake, "ref_a", "turn_1", "item_2", "call_2");

    const state = askDockStore.getState().byRef.get("ref_a");
    expect(state?.batches.length).toBeGreaterThan(0);
    expect(state?.pendingGreeted).toBe(true);
    expect(state?.activationEpoch).toBe(epoch);
  });
});

describe("hydrated ask_user reconciliation", () => {
  afterEach(() => {
    resetOutlineTranscriptSyncForTests();
  });

  test("restores recommended option and ordering after an omitted ask_user body hydrates while preserving entered answers", async () => {
    setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
    const fake = connectReadyFakeClient((client) => {
      client.scriptHandshake({
        serverInfo: { name: "outline-fake", version: "0.0.0" },
        protocolVersion: 1,
        sourceId: "outline-test",
        features: { historyOutlineV1: true },
      } as never);
    });
    const fullArgs = askUserArgs([
      {
        header: "Strategy",
        question: "Which approach?",
        options: [
          { label: "Recommended", description: "Full detail ".repeat(80), recommended: true },
          { label: "Fallback", description: "Other detail ".repeat(80) },
        ],
      },
      {
        header: "Scope",
        question: "How broad?",
        options: [
          { label: "Narrow", description: "Just this" },
          { label: "Wide", description: "Everything" },
        ],
      },
    ]);
    let resolveFetch: ((value: ThreadHistoryItemsFetchResponse) => void) | undefined;
    fake.on("thread/read", () => ({
      thread: testThread("ref_ask_hydrated", {
        evener: { ref: "ref_ask_hydrated", capabilities: CAPABILITIES, queue: { revision: 0 }, askPending: true },
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "outline",
            items: [
              {
                id: "item_ask",
                turnId: "turn_1",
                type: "commandExecution",
                toolName: "ask_user",
                callId: "call_big",
                status: "completed",
                transcriptKey: "key_ask",
                position: { entry: 1, item: 0 },
                version: 1,
                bodyOmitted: true,
                outlineMeta: {
                  askUser: {
                    questions: [
                      {
                        header: "Strategy",
                        question: "Which approach?",
                        // Wire outline omits the recommended flag and may list options differently.
                        optionLabels: ["Fallback", "Recommended"],
                        optionDetails: ["Other", "Full"],
                      },
                      {
                        header: "Scope",
                        question: "How broad?",
                        optionLabels: ["Narrow", "Wide"],
                        optionDetails: ["Just this", "Everything"],
                      },
                    ],
                  },
                },
              },
            ],
          } as never,
        ],
      }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 2 },
    }));
    fake.on(
      "evener/thread/history/items/fetch",
      () =>
        new Promise((resolve) => {
          resolveFetch = resolve;
        }),
    );

    await threadsStore.getState().ensureThread("ref_ask_hydrated");
    expect(outlineHydratorFor("ref_ask_hydrated")).toBeDefined();

    // Before hydration, the outline question is answerable without the recommended flag.
    const before = askDockStore.getState().byRef.get("ref_ask_hydrated");
    expect(before?.batches[0]?.questions.map((q) => q.key)).toEqual(["call_big:0", "call_big:1"]);
    expect(before?.batches[0]?.questions[0]?.options.some((o) => o.recommended)).toBe(false);

    // User already answered the second question while hydration is still in flight.
    askDockStore.setAnswer("ref_ask_hydrated", "call_big:1", { kind: "option", labels: ["Wide"] });

    // Wait for the hydrator batch timer to issue thread/history/items/fetch, then resolve it.
    await new Promise((resolve) => setTimeout(resolve, 60));
    expect(resolveFetch).toBeDefined();
    resolveFetch?.({
      items: [
        {
          id: "item_ask",
          turnId: "turn_1",
          type: "commandExecution",
          toolName: "ask_user",
          callId: "call_big",
          status: "completed",
          transcriptKey: "key_ask",
          position: { entry: 1, item: 0 },
          version: 1,
          argumentsJson: fullArgs,
        },
      ],
    });
    await new Promise((resolve) => setTimeout(resolve, 40));

    const after = askDockStore.getState().byRef.get("ref_ask_hydrated");
    const first = after?.batches[0]?.questions[0];
    expect(first?.key).toBe("call_big:0");
    expect(first?.options.map((o) => o.label)).toEqual(["Recommended", "Fallback"]);
    expect(first?.options[0]?.recommended).toBe(true);
    expect(after?.answers["call_big:0"]?.resolution).toEqual({ kind: "option", labels: ["Recommended"] });
    expect(after?.answers["call_big:1"]?.resolution).toEqual({ kind: "option", labels: ["Wide"] });
  });

  test("hydrates an omitted pending ask_user body on warm foreground restore after background warm-up without another thread/read", async () => {
    setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
    const fake = connectReadyFakeClient((client) => {
      client.scriptHandshake({
        serverInfo: { name: "outline-fake", version: "0.0.0" },
        protocolVersion: 1,
        sourceId: "outline-test",
        features: { historyOutlineV1: true },
      } as never);
    });
    const fullArgs = askUserArgs([
      {
        header: "Deploy",
        question: "Ship now?",
        options: [
          { label: "Ship", description: "Full detail ".repeat(80), recommended: true },
          { label: "Hold", description: "Other detail ".repeat(80) },
        ],
      },
    ]);
    fake.on("thread/read", () => ({
      thread: testThread("ref_ask_warm", {
        evener: { ref: "ref_ask_warm", capabilities: CAPABILITIES, queue: { revision: 0 }, askPending: true },
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "outline",
            items: [
              {
                id: "item_ask_warm",
                turnId: "turn_1",
                type: "commandExecution",
                toolName: "ask_user",
                callId: "call_warm",
                status: "completed",
                transcriptKey: "key_ask_warm",
                position: { entry: 1, item: 0 },
                version: 1,
                bodyOmitted: true,
                outlineMeta: {
                  askUser: {
                    questions: [
                      {
                        header: "Deploy",
                        question: "Ship now?",
                        optionLabels: ["Hold", "Ship"],
                        optionDetails: ["Other", "Full"],
                      },
                    ],
                  },
                },
              },
            ],
          } as never,
        ],
      }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 2 },
    }));
    fake.on("evener/thread/history/items/fetch", () => ({
      items: [
        {
          id: "item_ask_warm",
          turnId: "turn_1",
          type: "commandExecution",
          toolName: "ask_user",
          callId: "call_warm",
          status: "completed",
          transcriptKey: "key_ask_warm",
          position: { entry: 1, item: 0 },
          version: 1,
          argumentsJson: fullArgs,
        },
      ],
    }));

    const bg = acquireBackgroundThread("ref_ask_warm");
    try {
      await bg.ready;
      await settleOutlineWritesForTests();

      const readsBefore = fake.calls.filter((call) => call.method === "thread/read").length;
      await threadsStore.getState().ensureThread("ref_ask_warm");
      // Foreground restore reuses the complete cached outline with zero wire reads.
      expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(readsBefore);

      // Automatic ask_user hydration runs on the restored model and updates AskDock.
      await new Promise((resolve) => setTimeout(resolve, 100));
      const state = askDockStore.getState().byRef.get("ref_ask_warm");
      const q = state?.batches[0]?.questions[0];
      expect(q?.options.map((o) => o.label)).toEqual(["Ship", "Hold"]);
      expect(q?.options[0]?.recommended).toBe(true);
      threadsStore.getState().releaseThread("ref_ask_warm");
    } finally {
      await bg.release();
    }
  });
});
