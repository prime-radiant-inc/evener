// @vitest-environment jsdom

import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { useEffect } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { appliedReceipt } from "../../../../mutationReceiptTestUtils";
import "../../../../testing/cloneableBlob";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import { setMutationClientIdentityForTests } from "../../../../stores/mutationClientIdentity";
import type { MutationIntent } from "../../../../stores/mutationOutbox";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  installMutationBroadcastChannelForTests,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
  useThreadsStore,
} from "../../../../stores/threads";
import { readResponse } from "../../../../stores/threadsSessionActionsTestUtils";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { emitHistoryUpdated, type TestThreadOverrides } from "../../../../threadTestUtils";
import {
  editQueuedPendingTurn,
  pendingTurnEntries,
  refreshPendingTurnsProjection,
  removeQueuedPendingTurn,
  resetPendingTurnsStoreForTests,
  usePendingMessages,
} from "./pendingTurnsStore";
import { flushPendingTurnsProjectionForTests } from "./testing/flushPendingTurnsProjection";

const REF = "ref_a";
const THREAD = `thr_${REF}`;

// The other tab, as this one meets it: writes to the storage they share, and
// messages on the channel between them.
let shared: MutationOutboxIndexedDB;
let posted: { targetRef: string; recorded?: string[] }[];
let channel: EventTarget;
let uninstallChannel: () => void;

function fromOtherTab(data: unknown): void {
  channel.dispatchEvent(new MessageEvent("message", { data }));
}

function recordedByOtherTab(...recorded: string[]): void {
  fromOtherTab({ version: 1, targetRef: REF, recorded });
}

beforeEach(() => {
  globalThis.indexedDB = new IDBFactory();
  setMutationClientIdentityForTests(undefined);
  localStorage.clear();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  posted = [];
  uninstallChannel = installMutationBroadcastChannelForTests(() => {
    const created = Object.assign(new EventTarget(), {
      postMessage: (message: unknown) => posted.push(message as (typeof posted)[number]),
      close() {},
    });
    channel = created;
    return created;
  });
  setMutationStorageForTests(new MutationOutboxIndexedDB());
  shared = new MutationOutboxIndexedDB();
});

afterEach(() => {
  cleanup();
  uninstallChannel();
  shared.close();
  vi.restoreAllMocks();
});

const HISTORY = [{ id: "turn_0", status: "completed", itemsView: "full", items: [said("item_0", "older")] }];

function said(id: string, clientMutationId: string, text = "earlier") {
  return { type: "userMessage", id, turnId: "turn_0", clientMutationId, content: [{ type: "text", text }] };
}

function session(overrides: TestThreadOverrides = {}): TestThreadOverrides {
  return { status: { type: "idle" }, turns: HISTORY as never, ...overrides };
}

async function open(overrides: TestThreadOverrides = session()): Promise<FakeClient> {
  const fake = connectReadyFakeClient((client) => {
    client.on("thread/read", () => readResponse(REF, overrides));
    for (const method of ["turn/start", "turn/queue", "turn/steer"] as const) {
      client.on(method, () => new Promise<never>(() => undefined));
    }
  });
  await threadsStore.getState().ensureThread(REF);
  await flushPendingTurnsProjectionForTests();
  return fake;
}

function written(text: string, method: MutationIntent["method"] = "turn/start"): MutationIntent {
  const input = [{ type: "text" as const, text }];
  return {
    targetRef: REF,
    threadId: THREAD,
    method,
    payload: { ref: REF, input },
    attachments: [],
    optimisticDisplay: { method, input },
  };
}

// One message waiting in the shared storage, shown by this tab.
async function shownMessage(text: string): Promise<string> {
  const { clientMutationId } = await shared.enqueueIntent(written(text));
  await refresh();
  return clientMutationId;
}

async function refresh(): Promise<void> {
  await act(async () => {
    await refreshPendingTurnsProjection(REF);
  });
  await flushPendingTurnsProjectionForTests();
}

async function settled(step: () => unknown): Promise<void> {
  await act(async () => {
    await step();
  });
  await flushPendingTurnsProjectionForTests();
}

function shownIds() {
  const view = renderHook(() => usePendingMessages(REF));
  return () => view.result.current.map((row) => row.id);
}

function recordedItem(clientMutationId: string, drained: string[] = []) {
  return {
    ...said("item_1", clientMutationId),
    conversationInputIds: [...drained, clientMutationId].map((inputId) => `client:${inputId}`),
    turnId: "turn_1",
    transcriptKey: "key_1",
    position: { entry: 1, item: 0 },
    version: 1,
    status: "completed",
  };
}

function recordHere(fake: FakeClient, clientMutationId: string, drained: string[] = []): void {
  emitHistoryUpdated(fake, REF, THREAD, {
    snapshot: { incarnation: "inc-1", length: 1 },
    turns: [{ id: "turn_1", version: 1, status: "completed", itemsView: "full" }] as never,
    items: [recordedItem(clientMutationId, drained)] as never,
  });
}

function readAgain(fake: FakeClient, overrides: TestThreadOverrides): Promise<unknown> {
  fake.on("thread/read", () => readResponse(REF, overrides));
  return threadsStore.getState().refreshThread(REF);
}

test("a message another tab saw recorded stays until this tab's own history shows it", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  expect(ids()).toEqual([id]);

  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  expect(ids()).toEqual([id]);
  await refresh();
  expect(ids()).toEqual([id]);

  act(() => recordHere(fake, id));
  expect(ids()).toEqual([]);
  await refresh();
  expect(ids()).toEqual([]);
});

test("a message whose row this tab already found gone comes back with the other tab's word", async () => {
  await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await shared.settleApplied(id);
  await refresh();
  expect(ids()).toEqual([]);

  await settled(() => recordedByOtherTab(id));
  expect(ids()).toEqual([id]);
});

test("a late word about a message this tab's history already shows draws nothing", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await settled(async () => {
    recordHere(fake, id);
    await shared.settleApplied(id);
  });
  await settled(() => recordedByOtherTab(id));
  expect(ids()).toEqual([]);
});

// What a tab without the field sends, what a broken one could, and a lost message.
test.each([
  ["no field", () => fromOtherTab({ version: 1, targetRef: REF })],
  ["not a list", () => fromOtherTab({ version: 1, targetRef: REF, recorded: "all" })],
  ["no usable id", () => fromOtherTab({ version: 1, targetRef: REF, recorded: [1, null, ""] })],
  ["no message", () => {}],
])("a removed row goes when nothing says it was recorded: %s", async (_name, announce) => {
  await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await shared.settleApplied(id);
  await settled(announce);
  await refresh();
  expect(ids()).toEqual([]);
});

test("a word about another message or another session keeps nothing", async () => {
  await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await shared.settleApplied(id);
  await settled(() => {
    recordedByOtherTab("someone-else");
    fromOtherTab({ version: 1, targetRef: "ref_b", recorded: [id] });
  });
  await refresh();
  expect(ids()).toEqual([]);
});

test("a read asked for before the other tab's word does not end the row, a later one does", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  let answer: () => void = () => {};
  fake.on("thread/read", async () => {
    await new Promise<void>((resolve) => {
      answer = resolve;
    });
    return readResponse(REF, session());
  });
  const reads = () => fake.calls.filter((call) => call.method === "thread/read").length;
  const before = reads();
  let earlier: Promise<unknown> = Promise.resolve();
  await settled(() => {
    earlier = threadsStore.getState().refreshThread(REF);
  });
  expect(reads()).toBeGreaterThan(before);
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  await settled(async () => {
    answer();
    await earlier;
  });
  expect(ids()).toEqual([id]);

  await settled(() => readAgain(fake, session()));
  expect(ids()).toEqual([]);
  await refresh();
  expect(ids()).toEqual([]);
});

test("a read asked for once the row was gone ends it, also when the other tab's word comes before the answer", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await shared.settleApplied(id);
  await refresh();
  let answer: () => void = () => {};
  const asked = new Promise<void>((resolve) => {
    fake.on("thread/read", async () => {
      resolve();
      await new Promise<void>((release) => {
        answer = release;
      });
      return readResponse(REF, session());
    });
  });
  const reading = threadsStore.getState().refreshThread(REF);
  await asked;
  await settled(() => recordedByOtherTab(id));
  expect(ids()).toEqual([id]);
  await settled(async () => {
    answer();
    await reading;
  });
  expect(ids()).toEqual([]);
});

test("a read that still lists the message as queued shows it once", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  await settled(() =>
    readAgain(
      fake,
      session({
        evener: {
          queue: { revision: 2, depth: 1, ids: ["queue_1"], clientMutationIds: [id], texts: ["typed here"] },
        } as never,
      }),
    ),
  );
  expect(ids()).toHaveLength(1);
});

test("a read without any history does not end the row", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  await settled(() => readAgain(fake, session({ turns: [] })));
  expect(ids()).toEqual([id]);
});

test("the row goes with the conversation it was written in", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  await settled(() => readAgain(fake, { id: "thr_new", status: { type: "idle" }, turns: [] }));
  expect(ids()).toEqual([]);
});

test("the row does not outlive this tab's view of the session", async () => {
  await open();
  const id = await shownMessage("typed here");
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  await settled(() => threadsStore.getState().releaseThread(REF));
  expect(threadsStore.getState().threads.has(REF)).toBe(false);
  expect(pendingTurnEntries(REF)).toEqual([]);
  await settled(() => threadsStore.getState().ensureThread(REF));
  const ids = shownIds();
  await refresh();
  expect(ids()).toEqual([]);
});

test("a message recorded as part of another one is not drawn beside it", async () => {
  const fake = await open();
  const ids = shownIds();
  const id = await shownMessage("typed here");
  await settled(async () => {
    await shared.settleApplied(id);
    recordedByOtherTab(id);
  });
  expect(ids()).toEqual([id]);
  await settled(() => {
    fake.emitNotification({
      method: "history/updated",
      params: {
        ref: REF,
        threadId: THREAD,
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: "inc-1", length: 1 },
        turns: [{ id: "turn_1", version: 1, status: "completed", itemsView: "full" }],
        items: [
          {
            ...said("item_1", "steer"),
            conversationInputIds: [`client:${id}`, "client:steer"],
            turnId: "turn_1",
            transcriptKey: "key_1",
            position: { entry: 1, item: 0 },
            version: 1,
            status: "completed",
          },
        ],
      },
    } as never);
  });
  expect(ids()).toEqual([]);
});

// A removed row that no word explains stays remembered for its session.
test.each([
  ["no removed row", false],
  ["a removed row", true],
])("output in a background session reads none of its turns: %s", async (_name, withRemovedRow) => {
  const fake = connectReadyFakeClient((client) => client.on("thread/read", () => readResponse(REF, session())));
  const background = acquireBackgroundThread(REF);
  const key = "tool:call_1";
  const target = { ref: REF, threadId: THREAD };
  const send = (notification: unknown) => fake.emitNotification(notification as never);
  try {
    await background.ready;
    await flushPendingTurnsProjectionForTests();
    if (withRemovedRow) {
      const id = await shownMessage("taken back");
      await shared.settleApplied(id);
      await refresh();
    }
    send({
      method: "overlay/upserted",
      params: {
        ...target,
        item: {
          key,
          kind: "tool",
          roundId: "r1",
          turnId: "turn_1",
          item: { type: "commandExecution", id: key, turnId: "turn_1", output: "", status: "inProgress" },
        },
      },
    });
    let reads = 0;
    const publish = threadsStore.setState;
    vi.spyOn(threadsStore, "setState").mockImplementation((update) => {
      const next = typeof update === "function" ? update(threadsStore.getState()) : update;
      const model = next.threads?.get(REF);
      const turns = model && Object.getOwnPropertyDescriptor(model, "turns");
      if (model && turns?.get) {
        const { get } = turns;
        Object.defineProperty(model, "turns", {
          ...turns,
          get() {
            reads += 1;
            return get.call(model);
          },
        });
      }
      publish(next);
    });
    for (let chunk = 0; chunk < 20; chunk += 1) {
      send({ method: "overlay/delta", params: { ...target, key, field: "output", delta: "x" } });
    }
    expect(reads).toBe(0);
    const model = threadsStore.getState().threads.get(REF);
    const shown = model?.turns.flatMap((turn) => turn.items).find((item) => item.overlayKey === key);
    expect(shown?.output).toBe("x".repeat(20));
    expect(reads).toBe(1);
  } finally {
    background.release();
  }
});

// A second page: its own copy of every module, over the storage both share.
async function secondTab() {
  vi.resetModules();
  const threads = await import("../../../../stores/threads");
  const outbox = await import("../../../../stores/mutationOutboxIndexedDB");
  const connection = await import("../../../../testing/connectionTestUtils");
  const pending = await import("./pendingTurnsStore");
  const { settleProjectionWorkForTests } = await import("./testing/flushPendingTurnsProjection");
  const target = new EventTarget();
  threads.installMutationBroadcastChannelForTests(() => Object.assign(target, { postMessage() {}, close() {} }));
  threads.setMutationStorageForTests(new outbox.MutationOutboxIndexedDB());
  // Reads that never answer: this tab may send nothing, so its rows wait.
  connection.connectReadyFakeClient((client) => {
    client.on("thread/read", () => new Promise<never>(() => undefined));
  });
  void threads.threadsStore.getState().ensureThread(REF);
  await pending.refreshPendingTurnsProjection();
  await settleProjectionWorkForTests();
  return {
    ids: (ref: string) => pending.pendingTurnEntries(ref).map((row) => row.id),
    // What the first tab posted, and then one scan of the shared storage.
    async hearAndScan() {
      for (const data of posted.splice(0)) target.dispatchEvent(new MessageEvent("message", { data }));
      window.dispatchEvent(new Event("focus"));
      await settleProjectionWorkForTests();
    },
    close: () => threads.resetThreadsStoreForTests(),
  };
}

// The other side: what this tab tells the others.
test("a message the person edits goes in the other tab, also while another session has one waiting", async () => {
  const fake = await open();
  // Offline, so that the message waits and can be edited.
  fake.emitStateChange("reconnecting");
  const { clientMutationId: id } = await shared.enqueueIntent(written("to edit", "turn/queue"));
  const { clientMutationId: waiting } = await shared.enqueueIntent({
    ...written("waits", "turn/queue"),
    targetRef: "ref_b",
    threadId: "thr_ref_b",
  });
  await refresh();
  const other = await secondTab();
  try {
    await other.hearAndScan();
    expect(other.ids(REF)).toEqual([id]);
    expect(other.ids("ref_b")).toEqual([waiting]);
    let edited: unknown;
    await settled(async () => {
      edited = await editQueuedPendingTurn(id, REF);
    });
    expect(edited).toBeDefined();
    await other.hearAndScan();
    expect(other.ids(REF)).toEqual([]);
    expect(other.ids("ref_b")).toEqual([waiting]);
  } finally {
    other.close();
  }
});

test("a tab names the row it removed because its history shows the message, and only that row", async () => {
  const fake = await open();
  const id = await shownMessage("recorded");
  const waiting = await shownMessage("still waiting");
  posted.length = 0;
  await settled(() => recordHere(fake, id));
  await vi.waitFor(async () =>
    expect((await shared.listOutbox(REF)).map((row) => row.clientMutationId)).toEqual([waiting]),
  );
  await flushPendingTurnsProjectionForTests();
  expect(posted.flatMap((message) => message.recorded ?? [])).toEqual([id]);
  expect(posted.filter((message) => message.recorded).map((message) => message.targetRef)).toEqual([REF]);
});

test("a read that shows the message names its removed row", async () => {
  const fake = await open();
  const id = await shownMessage("recorded");
  posted.length = 0;
  await settled(() => readAgain(fake, session({ turns: [{ ...HISTORY[0], items: [said("item_0", id)] }] as never })));
  expect(posted.flatMap((message) => message.recorded ?? [])).toEqual([id]);
});

test("a message the person takes back names nothing, and the other tabs drop it at once", async () => {
  await open();
  const ids = shownIds();
  const { clientMutationId: id } = await shared.enqueueIntent(written("taken back", "turn/queue"));
  await refresh();
  posted.length = 0;
  let removed = false;
  await settled(async () => {
    removed = await removeQueuedPendingTurn(id, REF);
  });
  expect(removed).toBe(true);
  expect(posted).toEqual([{ version: 1, targetRef: REF }]);
  expect(ids()).toEqual([]);
});

test("a message another tab's person took back goes on that tab's word", async () => {
  await open();
  const ids = shownIds();
  const { clientMutationId: id } = await shared.enqueueIntent(written("taken back", "turn/queue"));
  await refresh();
  expect(ids()).toEqual([id]);
  const { record, stopEpoch } = await shared.getOutboxWithStopEpoch(id);
  if (!record) throw new Error("missing queued row");
  expect(await shared.removeQueuedMessage(record, { stopEpoch })).toBe(true);
  await settled(() => fromOtherTab({ version: 1, targetRef: REF }));
  expect(ids()).toEqual([]);
});

test("a canceled message names nothing", async () => {
  const fake = await open();
  const id = await shownMessage("stopped");
  posted.length = 0;
  await settled(() =>
    readAgain(fake, session({ evener: { conversationProvenance: { retiredInputs: [`client:${id}`] } } as never })),
  );
  expect(await shared.listOutbox(REF)).toEqual([]);
  expect(posted.flatMap((message) => message.recorded ?? [])).toEqual([]);
});

test("a message only accepted, not recorded, names nothing", async () => {
  const fake = await open();
  fake.on(
    "turn/start",
    (params) =>
      ({
        receipt: appliedReceipt(params.clientMutationId, THREAD, { projectionState: "pending" }),
        turn: { id: "turn_1", status: "inProgress", itemsView: "full" },
      }) as never,
  );
  const ids = shownIds();
  await settled(() => threadsStore.getState().send(REF, "accepted"));
  await vi.waitFor(async () => expect(await shared.listOptimistic(REF)).toHaveLength(1));
  await flushPendingTurnsProjectionForTests();
  expect(ids()).toHaveLength(1);
  expect(posted.flatMap((message) => message.recorded ?? [])).toEqual([]);
});

// This tab removes a row itself as soon as a history update names the message,
// also while a read holds that update back from the conversation it draws.

const RECORDED = "recorded here";

// How often the conversation shows the message, as a waiting row or as a
// recorded one, in every state it passed through.
function timesShown(clientMutationId: string): number[] {
  const seen: number[] = [];
  const count = () => {
    const rows = view.result.current.filter((row) => row.id === clientMutationId);
    const items = (threadsStore.getState().threads.get(REF)?.turns ?? [])
      .flatMap((turn) => turn.items)
      .filter(
        (item) =>
          item.clientMutationId === clientMutationId ||
          item.conversationInputIds?.includes(`client:${clientMutationId}`),
      );
    seen.push(rows.length + items.length);
  };
  const view = renderHook(() => usePendingMessages(REF));
  count();
  renderHook(() => {
    usePendingMessages(REF);
    useThreadsStore((state) => state.threads.get(REF));
    useEffect(count);
  });
  return seen;
}

async function acceptedMessage(fake: FakeClient, method: "turn/start" | "turn/steer" = "turn/start"): Promise<string> {
  fake.on(
    method,
    (params: { clientMutationId: string }) =>
      ({
        receipt: appliedReceipt(params.clientMutationId, THREAD, { projectionState: "pending" }),
        turn: { id: "turn_1", status: "inProgress", itemsView: "full" },
      }) as never,
  );
  const { clientMutationId } = await shared.enqueueIntent(written(RECORDED, method));
  await settled(() => fromOtherTab({ version: 1, targetRef: REF }));
  await vi.waitFor(async () => expect(await shared.listOptimistic(REF)).toHaveLength(1));
  await refresh();
  return clientMutationId;
}

interface HeldRead {
  answer(overrides: TestThreadOverrides): Promise<void>;
  fail(): Promise<void>;
}

// Every read from here on waits until the test answers it.
function holdReads(fake: FakeClient): HeldRead[] {
  const held: HeldRead[] = [];
  fake.on("thread/read", () => {
    return new Promise((resolve, reject) => {
      held.push({
        answer: (overrides) => settled(() => resolve(readResponse(REF, overrides))),
        fail: () => settled(() => reject(new Error("unavailable"))),
      });
    });
  });
  return held;
}

function pendingChanged(fake: FakeClient, ...ids: string[]): void {
  fake.emitNotification({
    method: "thread/pending-mutations/changed",
    params: {
      ref: REF,
      threadId: THREAD,
      pendingMutations: ids.map((clientMutationId) => ({ clientMutationId, text: RECORDED, state: "accepted" })),
    },
  } as never);
}

function withRecorded(clientMutationId: string): TestThreadOverrides {
  const turn = { ...HISTORY[0], id: "turn_1", version: 1, items: [recordedItem(clientMutationId)] };
  return session({ turns: [...HISTORY, turn] as never });
}

function startRead(): Promise<void> {
  // A refresh that a person asked for reports its own failure.
  return settled(
    () =>
      void threadsStore
        .getState()
        .refreshThread(REF)
        .catch(() => {}),
  );
}

// Accepts a message, starts a read, and records the message while it is out.
async function recordedDuringRead() {
  const fake = await open();
  const id = await acceptedMessage(fake);
  const shown = timesShown(id);
  const reads = holdReads(fake);
  await startRead();
  expect(reads).toHaveLength(1);
  await settled(() => {
    pendingChanged(fake, id);
    recordHere(fake, id);
    pendingChanged(fake);
  });
  await vi.waitFor(async () => expect(await shared.listOptimistic(REF)).toEqual([]));
  await refresh();
  return { fake, id, shown, reads };
}

function expectShownOnceThroughout(shown: number[]): void {
  expect(shown.length).toBeGreaterThan(0);
  expect(shown.filter((times) => times !== 1)).toEqual([]);
}

test.each([
  ["with the message", true],
  ["from before the message", false],
])("a message recorded while a read is out stays in sight until the answer: %s", async (_name, answered) => {
  const { id, shown, reads } = await recordedDuringRead();
  await reads[0]?.answer(answered ? withRecorded(id) : session());
  await refresh();
  expect(pendingTurnEntries(REF)).toEqual([]);
  expectShownOnceThroughout(shown);
});

test("a message recorded while a read is out stays in sight when that read fails and is repeated", async () => {
  let retry: () => void = () => {};
  const uninstall = installHydrationRetrySchedulerForTests((_attempt, run) => {
    retry = run;
    return () => {};
  });
  try {
    const { id, shown, reads } = await recordedDuringRead();
    await reads[0]?.fail();
    await refresh();
    await settled(() => retry());
    expect(reads).toHaveLength(2);
    await refresh();
    await reads[1]?.answer(withRecorded(id));
    await refresh();
    expect(pendingTurnEntries(REF)).toEqual([]);
    expectShownOnceThroughout(shown);
  } finally {
    uninstall();
  }
});

test("a message recorded while a read is out stays in sight when the connection is lost", async () => {
  const { fake, id, shown, reads } = await recordedDuringRead();
  await settled(() => fake.emitStateChange("reconnecting"));
  await refresh();
  await settled(() => fake.emitStateChange("ready"));
  expect(reads.length).toBeGreaterThan(1);
  await refresh();
  await reads.at(-1)?.answer(withRecorded(id));
  await refresh();
  expect(pendingTurnEntries(REF)).toEqual([]);
  expectShownOnceThroughout(shown);
});

test("a message recorded while a read is out goes when the next read no longer has it", async () => {
  const { fake, id, reads } = await recordedDuringRead();
  const ids = shownIds();
  expect(ids()).toEqual([id]);
  await startRead();
  await reads.at(-1)?.answer(session());
  await refresh();
  expect(ids()).toEqual([]);
  expect(fake.state).toBe("ready");
});

test("a message canceled elsewhere while a read is out goes with the answer", async () => {
  const fake = await open();
  const id = await acceptedMessage(fake);
  const ids = shownIds();
  const reads = holdReads(fake);
  await startRead();
  await settled(() => {
    pendingChanged(fake, id);
    pendingChanged(fake);
  });
  await reads[0]?.answer(session({ evener: { conversationProvenance: { retiredInputs: [`client:${id}`] } } as never }));
  await refresh();
  expect(ids()).toEqual([]);
});

// The queue frames ask for a read of their own, so the update that records the
// message always meets one that is still out.
test("a queued message that another one drains while a read is out stays in sight", async () => {
  const fake = await open();
  const id = await acceptedMessage(fake, "turn/steer");
  const shown = timesShown(id);
  const reads = holdReads(fake);
  await startRead();
  const queueChanged = (revision: number, queued: string[], consumed: string[]) =>
    fake.emitNotification({
      method: "thread/queueChanged",
      params: {
        ref: REF,
        threadId: THREAD,
        queue: { revision, depth: queued.length, ids: queued, clientMutationIds: queued, texts: queued },
        consumedClientMutationIds: consumed,
      },
    } as never);
  await settled(() => {
    queueChanged(2, [id], []);
    queueChanged(3, [], [id]);
  });
  await settled(() => recordHere(fake, "drain", [id]));
  await refresh();
  expect(reads.length).toBeGreaterThan(1);
  await reads.at(-1)?.answer(session({ evener: { queue: { revision: 3 } } as never }));
  await refresh();
  expect(pendingTurnEntries(REF)).toEqual([]);
  expect(await shared.listOptimistic(REF)).toEqual([]);
  expectShownOnceThroughout(shown);
});
