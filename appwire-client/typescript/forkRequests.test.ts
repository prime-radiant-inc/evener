import { describe, expect, test } from "vitest";
import { WireError } from "./errors";
import { type ForkParent, UnansweredForks } from "./forkRequests";
import type { TurnModel } from "./model";
import { FakeClient } from "./testing/fakeClient";
import type { ThreadForkParams, ThreadForkResponse } from "./types.gen";

const answer = { thread: { id: "child" } } as unknown as ThreadForkResponse;

function hub(announces = true) {
  const client = new FakeClient();
  const initialize = client.initializeResult;
  if (!initialize) throw new Error("FakeClient has no initialize result");
  client.scriptHandshake({
    ...initialize,
    features: { ...initialize.features, ...(announces ? { threadForkIdempotency: true } : {}) },
  });
  let outcome: Error | null = null;
  client.on("thread/fork", () => {
    if (outcome) throw outcome;
    return answer;
  });
  const forks = new UnansweredForks();
  let next = 0;
  return {
    /** Asks for a fork of `parent`, answered by `error` when there is one, and says what id went out. */
    async ask(
      params: ThreadForkParams,
      error: Error | null = null,
      parent: ForkParent | null = null,
    ): Promise<string | undefined> {
      outcome = error;
      await forks
        .send(client, params, parent, () => `id-${++next}`)
        .catch((caught: unknown) => {
          if (caught !== error) throw caught;
        });
      return (client.calls.at(-1)?.params as ThreadForkParams | undefined)?.clientMutationId;
    },
    lastParams: () => client.calls.at(-1)?.params,
  };
}

const lost = new Error("socket closed");
const refusal = (data: Record<string, unknown>) => new WireError("refused", -32000, data);

const forms: [string, ThreadForkParams][] = [
  ["aside", { ref: "local:a", aside: true }],
  ["deferred input", { ref: "local:a", sourceItemKey: "item-1", deferInput: true }],
  ["replaced text", { ref: "local:a", sourceItemKey: "item-1", editedInput: "new text" }],
];

type Row = { turn: string; entry?: number; type?: string; source?: string };

/** A parent that holds `rows` of its record. One without an entry is still streaming. */
function holding(...rows: Row[]): ForkParent {
  const turns = new Map<string, TurnModel>();
  for (const { turn: id, entry, type = "agentMessage", source } of rows) {
    const turn = turns.get(id) ?? { id, status: "inProgress", items: [] };
    turns.set(id, turn);
    turn.items.push({
      id: `${id}:${entry}`,
      turnId: id,
      type,
      text: "",
      ...(source === undefined ? {} : { source }),
      ...(entry === undefined ? {} : { position: { entry, item: 0 } }),
    });
  }
  return { turns: [...turns.values()] };
}

const message: Row = { turn: "t1", entry: 1, type: "userMessage" };
const reply: Row = { turn: "t1", entry: 2 };

describe("UnansweredForks", () => {
  test.each(forms)("%s keeps its id until it is answered", async (_form, params) => {
    const { ask } = hub();
    const first = await ask(params, lost);
    expect(first).toBeTruthy();
    expect(await ask(params, lost)).toBe(first);
    expect(await ask(params)).toBe(first);
    expect(await ask(params)).not.toBe(first);
  });

  test("an edited request has an id of its own", async () => {
    const { ask } = hub();
    const params: ThreadForkParams = { ref: "local:a", sourceItemKey: "item-1", editedInput: "one" };
    const first = await ask(params, lost);
    expect(await ask({ ...params, editedInput: "two" }, lost)).not.toBe(first);
  });

  test("requests from other places keep their own ids", async () => {
    const { ask } = hub();
    const aside: ThreadForkParams = { ref: "local:a", aside: true };
    const first = await ask(aside, lost);
    expect(await ask({ ref: "local:b", aside: true }, lost)).not.toBe(first);
    expect(await ask(aside, lost)).toBe(first);
  });

  test.each<[string, ForkParent, ForkParent]>([
    ["while the agent works on", holding(message, reply), holding(message, reply, { turn: "t1", entry: 3 })],
    ["while a reply streams", holding(message, reply), holding(message, reply, { turn: "t1", type: "userMessage" })],
    [
      "after the daemon steered the agent",
      holding(message, reply),
      holding(message, reply, { turn: "t1", entry: 3, type: "steering", source: "system" }),
    ],
    ["after a reread without the message", holding(message, reply), holding(reply, { turn: "t1", entry: 3 })],
    ["after a reread far into the same turn", holding(message, reply), holding({ turn: "t1", entry: 90 })],
    ["after a turn nobody asked for", holding(message, reply), holding(reply, { turn: "t2", entry: 3 })],
    ["after older items loaded", holding(reply), holding(message, reply)],
  ])("an aside keeps its id %s", async (_when, before, after) => {
    const { ask, lastParams } = hub();
    const params: ThreadForkParams = { ref: "local:a", aside: true };
    const first = await ask(params, lost, before);
    expect(await ask(params, lost, after)).toBe(first);
    expect(lastParams()).toEqual({ ...params, clientMutationId: first });
  });

  test.each<[string, ForkParent, ForkParent]>([
    ["a new message", holding(message, reply), holding(message, reply, { ...message, turn: "t2", entry: 3 })],
    [
      "a message into the running turn",
      holding(message, reply),
      holding(message, reply, { turn: "t1", entry: 3, type: "steering", source: "user" }),
    ],
    ["the first message", holding(), holding(message)],
    ["a message the client had not held before", holding(reply), holding(reply, { ...message, turn: "t2", entry: 3 })],
    ["later turns whose message a reread left out", holding(message, reply), holding({ turn: "t9", entry: 90 })],
  ])("an aside asked after %s has an id of its own", async (_what, before, after) => {
    const { ask } = hub();
    const params: ThreadForkParams = { ref: "local:a", aside: true };
    const first = await ask(params, lost, before);
    const second = await ask(params, lost, after);
    expect(second).not.toBe(first);
    expect(await ask(params, null, after)).toBe(second);
  });

  test("a fork from a chosen message keeps its id when the parent goes on", async () => {
    const { ask } = hub();
    const params: ThreadForkParams = { ref: "local:a", sourceItemKey: "item-1", deferInput: true };
    const first = await ask(params, lost, holding(message, reply));
    expect(await ask(params, null, holding(message, reply, { ...message, turn: "t2", entry: 3 }))).toBe(first);
  });

  test.each([{ mutationOutcome: "notAccepted" }, { mutationOutcome: "targetDeleted" }])(
    "a refusal for good frees the id: %j",
    async (data) => {
      const { ask } = hub();
      const params: ThreadForkParams = { ref: "local:a", aside: true };
      const first = await ask(params, refusal(data));
      expect(await ask(params)).not.toBe(first);
    },
  );

  test.each([
    { mutationOutcome: "unknown", retryDisposition: "automatic" },
    { mutationOutcome: "notAccepted", evenerErrorInfo: "connectionBackpressure" },
  ])("an answer that settles nothing keeps the id: %j", async (data) => {
    const { ask } = hub();
    const params: ThreadForkParams = { ref: "local:a", aside: true };
    const first = await ask(params, lost);
    expect(await ask(params, refusal(data))).toBe(first);
    expect(await ask(params)).toBe(first);
  });

  test("a hub that does not announce the feature gets today's request", async () => {
    const { ask, lastParams } = hub(false);
    const params: ThreadForkParams = { ref: "local:a", aside: true };
    expect(await ask(params, lost)).toBeUndefined();
    expect(lastParams()).toEqual(params);
  });
});
