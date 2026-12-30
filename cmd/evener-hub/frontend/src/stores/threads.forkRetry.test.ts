import "fake-indexeddb/auto";
import type { ThreadForkParams, ThreadForkResponse, ThreadItem } from "@evener/appwire-client";
import { afterEach, expect, test } from "vitest";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { emitHistoryUpdated } from "../threadTestUtils";
import { versionedReadResponse } from "./threadHydrationTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "./threads";

afterEach(() => resetThreadsStoreForTests());

test.each([
  { ref: "local:parent", opts: { aside: true } },
  { ref: "local:parent", opts: { sourceItemKey: "item-1", deferInput: true } },
])("a fork whose answer was lost is asked again under its id, across a new connection: %j", async ({ ref, opts }) => {
  const connect = (answer: () => ThreadForkResponse) =>
    connectFakeClient("ready", (fake) => {
      const initialize = fake.initializeResult;
      if (!initialize) throw new Error("FakeClient has no initialize result");
      fake.scriptHandshake({ ...initialize, features: { ...initialize.features, threadForkIdempotency: true } });
      fake.on("thread/fork", answer);
    });
  const sent = (fake: ReturnType<typeof connect>) =>
    fake.calls.filter((call) => call.method === "thread/fork").map((call) => call.params as ThreadForkParams);

  const before = connect(() => {
    throw new Error("socket closed");
  });
  await expect(threadsStore.getState().forkFromTurn(ref, opts)).rejects.toThrow();
  const id = sent(before)[0]?.clientMutationId;
  expect(id).toBeTruthy();

  const response = { thread: { id: "child" } } as unknown as ThreadForkResponse;
  const after = connect(() => response);
  await expect(threadsStore.getState().forkFromTurn(ref, opts)).resolves.toBe(response);
  await threadsStore.getState().forkFromTurn(ref, opts);
  expect(sent(after)[0]).toEqual({ ...opts, ref, clientMutationId: id });
  expect(sent(after)[1]?.clientMutationId).not.toBe(id);
});

test("an aside asked again after a new message is another request, and before one it is not", async () => {
  const ref = "local:asked-parent";
  const threadId = `thr_${ref}`;
  const item = (turnId: string, entry: number, type: string): ThreadItem => {
    const key = `apptranscript-item-v2:${turnId}:${entry}:0`;
    const position = { entry, item: 0 };
    return { id: key, transcriptKey: key, turnId, type, position, version: entry, text: `entry ${entry}` };
  };
  const recorded = [item("t1", 1, "userMessage"), item("t1", 2, "agentMessage")];
  const fake = connectFakeClient("ready", (client) => {
    const initialize = client.initializeResult;
    if (!initialize) throw new Error("FakeClient has no initialize result");
    client.scriptHandshake({ ...initialize, features: { ...initialize.features, threadForkIdempotency: true } });
    client.on("thread/read", (params) => {
      const turns = [{ id: "t1", itemsView: "full", status: "inProgress", version: recorded.length, items: recorded }];
      const response = versionedReadResponse(ref, { id: threadId, turns }, params.requestGeneration);
      return { ...response, snapshot: { incarnation: "inc-1", length: recorded.length } };
    });
    client.on("thread/fork", () => {
      throw new Error("socket closed");
    });
  });
  const ask = async () => {
    await expect(threadsStore.getState().forkFromTurn(ref, { aside: true })).rejects.toThrow();
    const params = fake.calls.filter((call) => call.method === "thread/fork").at(-1)?.params as ThreadForkParams;
    expect(params).toEqual({ ref, aside: true, clientMutationId: expect.any(String) });
    return params.clientMutationId;
  };
  await threadsStore.getState().ensureThread(ref);
  const first = await ask();

  recorded.push(item("t1", 3, "agentMessage"));
  emitHistoryUpdated(fake, ref, threadId, { snapshot: { incarnation: "inc-1", length: 3 }, items: recorded.slice(-1) });
  expect(await ask()).toBe(first);
  await threadsStore.getState().refreshThread(ref);
  expect(await ask()).toBe(first);

  emitHistoryUpdated(fake, ref, threadId, {
    snapshot: { incarnation: "inc-1", length: 4 },
    turns: [{ id: "t2", itemsView: "full", status: "inProgress", version: 4 }],
    items: [item("t2", 4, "userMessage")],
  });
  expect(await ask()).not.toBe(first);
});
