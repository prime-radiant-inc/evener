import type { ThreadForkParams, ThreadForkResponse } from "@evener/appwire-client";
import { expect, test } from "vitest";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { threadsStore } from "./threads";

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
