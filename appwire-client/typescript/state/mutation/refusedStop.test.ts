import { describe, expect, it } from "vitest";
import { WireError } from "../../errors";
import { FakeClient } from "../../testing/fakeClient";
import { MutationDispatcher } from "./dispatcher";
import type { MutationOutboxStorage } from "./outbox";
import type { MutationOutboxRecord } from "./records";
import { outboxRecord } from "./testing";

const REF = "local:one";

/** Refuses the first of two waiting requests with this data and returns what
 * became of it, and what was sent in all. */
async function refuseFirst(method: "turn/interrupt" | "turn/start", data: Record<string, unknown>) {
  const line: MutationOutboxRecord[] = [
    outboxRecord({ clientMutationId: "first", targetRef: REF, method }),
    outboxRecord({ clientMutationId: "behind", targetRef: REF, method: "turn/start" }),
  ];
  const became = new Map<string, string>();
  const leave = (id: string, outcome: string) => {
    became.set(id, outcome);
    line.splice(
      line.findIndex((record) => record.clientMutationId === id),
      1,
    );
  };
  const storage = {
    nextDispatchable: async () => line[0],
    getOutbox: async (id: string) => line.find((record) => record.clientMutationId === id),
    markAttempted: async () => true,
    settleApplied: async (id: string) => leave(id, "settled"),
    settleReceipt: async (id: string) => leave(id, "settled"),
    transferToRecovery: async (id: string, kind: string) => leave(id, kind),
  } as unknown as MutationOutboxStorage;
  const client = new FakeClient("ready");
  const answer = () => {
    if (client.calls.length === 1) throw new WireError("refused", -32013, { clientMutationId: "first", ...data });
    return { receipt: { clientMutationId: "behind", disposition: "applied", projectionState: "queued" } } as never;
  };
  client.on("turn/interrupt", answer);
  client.on("turn/start", answer);
  await new MutationDispatcher(storage, { getClient: () => client }).dispatchTargets([REF]);
  return { became: became.get("first"), sent: client.calls.map((call) => call.method) };
}

const notAccepted = { mutationOutcome: "notAccepted", retryDisposition: "none" };

describe("a refused Stop", () => {
  it.each(["turnNotRunning", "sessionUnavailable"])("is settled when nothing runs (%s)", async (evenerErrorInfo) => {
    expect(await refuseFirst("turn/interrupt", { evenerErrorInfo, ...notAccepted })).toEqual({
      became: "settled",
      sent: ["turn/interrupt", "turn/start"],
    });
  });

  it("stays refused for any other reason", async () => {
    const { became } = await refuseFirst("turn/interrupt", { evenerErrorInfo: "conflict", ...notAccepted });
    expect(became).toBe("rejected");
  });

  it("is not settled while its outcome is unknown", async () => {
    const unknown = { mutationOutcome: "unknown", retryDisposition: "automatic" };
    const { became, sent } = await refuseFirst("turn/interrupt", { evenerErrorInfo: "sessionUnavailable", ...unknown });
    expect(became).toBeUndefined();
    expect(sent).toEqual(["turn/interrupt"]);
  });

  it("settles no message refused with the same reason", async () => {
    const { became } = await refuseFirst("turn/start", { evenerErrorInfo: "turnNotRunning", ...notAccepted });
    expect(became).toBe("rejected");
  });
});
