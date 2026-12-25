// @vitest-environment jsdom

import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { appliedReceipt } from "../../../../mutationReceiptTestUtils";
import "../../../../testing/cloneableBlob";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import { setMutationClientIdentityForTests } from "../../../../stores/mutationClientIdentity";
import type { MutationIntent } from "../../../../stores/mutationOutbox";
import { MutationOutboxIndexedDB } from "../../../../stores/mutationOutboxIndexedDB";
import {
  installMutationBroadcastChannelForTests,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "../../../../stores/threads";
import { readResponse } from "../../../../stores/threadsSessionActionsTestUtils";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { emitHistoryUpdated, type TestThreadOverrides } from "../../../../threadTestUtils";
import {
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

function recordHere(fake: FakeClient, clientMutationId: string): void {
  emitHistoryUpdated(fake, REF, THREAD, {
    snapshot: { incarnation: "inc-1", length: 1 },
    turns: [{ id: "turn_1", version: 1, status: "completed", itemsView: "full" }] as never,
    items: [
      {
        ...said("item_1", clientMutationId),
        turnId: "turn_1",
        transcriptKey: "key_1",
        position: { entry: 1, item: 0 },
        version: 1,
        status: "completed",
      },
    ] as never,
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

// The other side: what this tab tells the others.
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
