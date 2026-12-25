import { describe, expect, test } from "vitest";
import { WireError } from "./errors";
import { UnansweredForks } from "./forkRequests";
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
    /** Asks for a fork, answered by `error` when there is one, and says what id went out. */
    async ask(params: ThreadForkParams, error: Error | null = null): Promise<string | undefined> {
      outcome = error;
      await forks
        .send(client, params, () => `id-${++next}`)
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
