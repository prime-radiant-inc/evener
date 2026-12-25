import { describe, expect, it } from "vitest";
import type { ThreadModel } from "../../model";
import { hydrateThread } from "../../transcriptHistory";
import type { InputItem, PendingMutation, QueueState, ThreadItem, ThreadReadResponse } from "../../types.gen";
import { type ConsumedQueueEntry, type PendingMessage, projectPendingMessages } from "./pendingMessages";
import type { MutationOptimisticRecord, MutationOutboxRecord, MutationRecoveryRecord } from "./records";

const REF = "local:s1";
const QUEUE: QueueState = {
  revision: 2,
  depth: 2,
  ids: ["entry-1", "entry-2"],
  clientMutationIds: ["queued-1", "queued-2"],
  texts: ["FIRST", "SECOND"],
  preview: ["FIRST", "SECOND"],
};
const EMPTY_QUEUE: QueueState = { revision: 3, depth: 0 };

function session(state: { queue?: QueueState; pending?: PendingMutation[]; items?: ThreadItem[] }): ThreadModel {
  const response = {
    thread: {
      id: "thread-1",
      sessionId: "thread-1",
      status: { type: "active" },
      evener: {
        ref: REF,
        mutationStateAuthoritative: true,
        queue: state.queue ?? QUEUE,
        pendingMutations: state.pending ?? [],
      },
      turns: [{ id: "turn-1", status: "inProgress", itemsView: "full", items: state.items ?? [] }],
    },
  } as unknown as ThreadReadResponse;
  return hydrateThread(response, REF, 1_000);
}

function accepted(
  method: "turn/drainAsSteer" | "turn/promoteQueuedAsSteer",
  text: string,
  queueEntryIds: string[],
  attached: InputItem[] = [],
): MutationOptimisticRecord {
  const input = [...(text === "" ? [] : [{ type: "text", text }]), ...attached];
  return {
    clientMutationId: "steer",
    targetRef: REF,
    threadId: "thread-1",
    intentSequence: 3,
    createdAt: 3_000,
    method,
    payload: {
      clientMutationId: "steer",
      ref: REF,
      ...(method === "turn/drainAsSteer" ? { input, expectedQueueRevision: 2 } : { expectedEntryId: queueEntryIds[0] }),
    },
    optimisticDisplay: { method, input },
    attachments: [],
    state: "accepted",
    queueEntryIds,
  } as unknown as MutationOptimisticRecord;
}

const drain = accepted("turn/drainAsSteer", "TYPED", ["entry-1", "entry-2"]);

function rows(
  model: ThreadModel,
  optimistic: MutationOptimisticRecord[],
  consumedQueueEntries: ConsumedQueueEntry[] = [],
  previousMessages: PendingMessage[] = [],
  sent: { outbox?: MutationOutboxRecord[]; recovery?: MutationRecoveryRecord[] } = {},
): PendingMessage[] {
  return projectPendingMessages({
    ref: REF,
    outbox: sent.outbox ?? [],
    optimistic,
    recovery: sent.recovery ?? [],
    consumedQueueEntries,
    previousMessages,
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: false,
    isOwnMutationRecord: () => true,
  });
}

const texts = (messages: PendingMessage[]) => messages.map((message) => message.text);

const carried: ConsumedQueueEntry[] = ["FIRST", "SECOND"].map((text, index) => ({
  entryId: `entry-${index + 1}`,
  clientMutationId: `queued-${index + 1}`,
  text,
  textComplete: true,
  imageCount: 0,
  skillNames: [],
  commandNames: [],
}));

describe("messages an accepted steer took from the queue", () => {
  it.each([
    ["the queue still lists them", QUEUE, []],
    ["they left the queue", EMPTY_QUEUE, carried],
  ])("stay visible until the session names the steer, when %s", (_, queue, consumed) => {
    const before = rows(session({}), []);
    const taken = rows(session({ queue }), [drain], consumed, before);

    expect(texts(taken)).toEqual(["FIRST", "SECOND", "TYPED"]);
    expect(taken.slice(0, 2).map((row) => row.state)).toEqual(["delivering", "delivering"]);
    // The queue no longer has them to steer, edit or remove, and the rows are
    // the ones the reader already saw.
    expect(taken.every((row) => row.queueIndex === undefined && row.queueEntryId === undefined)).toBe(true);
    expect(taken.slice(0, 2).map((row) => row.displayId)).toEqual(before.map((row) => row.displayId));
  });

  it.each([
    ["the queue still lists them", QUEUE, []],
    ["they left the queue", EMPTY_QUEUE, carried],
  ])("become one row with the steer once the session names it, when %s", (_, queue, consumed) => {
    const named: PendingMutation = {
      clientMutationId: "steer",
      method: "turn/drainAsSteer",
      input: [{ type: "text", text: "FIRST\nSECOND\nTYPED" }],
      queueEntryIds: ["entry-1", "entry-2"],
      executionState: "accepted",
    } as PendingMutation;

    expect(texts(rows(session({ queue, pending: [named] }), [drain], consumed))).toEqual(["FIRST\nSECOND\nTYPED"]);
  });

  it.each([
    ["the queue still lists them", QUEUE, []],
    ["they left the queue", EMPTY_QUEUE, carried],
  ])("end with the recorded steer, before a current read, when %s", (_, queue, consumed) => {
    const recorded = {
      id: "item-1",
      turnId: "turn-1",
      type: "steering",
      source: "user",
      text: "FIRST\nSECOND\nTYPED",
      clientMutationId: "steer",
      conversationInputIds: ["client:queued-1", "client:queued-2", "client:steer"],
    } as unknown as ThreadItem;

    expect(rows(session({ queue, items: [recorded] }), [drain], consumed)).toEqual([]);
  });

  it("keep their place and actions while the steer is under way, and after it was refused", () => {
    const { queueEntryIds: _ids, optimisticDisplay: _display, ...sent } = drain;
    const outbox = { ...sent, state: "submitting" } as unknown as MutationOutboxRecord;
    const refused = { ...sent, recoveryKind: "definiteRejection" } as unknown as MutationRecoveryRecord;
    const waiting = rows(session({}), []);
    const queued = (messages: PendingMessage[]) =>
      messages
        .filter((row) => row.method === "queue")
        .map(({ text, state, queueIndex, queueEntryId }) => ({ text, state, queueIndex, queueEntryId }));

    expect(queued(waiting)).toHaveLength(2);
    expect(queued(rows(session({}), [], [], waiting, { outbox: [outbox] }))).toEqual(queued(waiting));
    expect(queued(rows(session({}), [], [], waiting, { recovery: [refused] }))).toEqual(queued(waiting));
  });

  it("leave a message alone that the steer did not take", () => {
    const partly = rows(session({}), [accepted("turn/drainAsSteer", "TYPED", ["entry-1"])]);

    expect(partly.find((row) => row.text === "FIRST")).toMatchObject({ state: "delivering" });
    expect(partly.find((row) => row.text === "SECOND")).toMatchObject({
      state: "queued",
      queueIndex: 1,
      queueEntryId: "entry-2",
    });
  });

  it("stay on their way while the session still lists them as accepted after they left the queue", () => {
    const listed = ["FIRST", "SECOND"].map((text, index) => ({
      clientMutationId: `queued-${index + 1}`,
      method: "turn/queue",
      input: [{ type: "text", text }],
      queueEntryIds: [`entry-${index + 1}`],
      executionState: "accepted",
    })) as PendingMutation[];
    const before = rows(session({ pending: listed }), []);
    const taken = rows(session({ queue: EMPTY_QUEUE, pending: listed }), [drain], carried, before);

    expect(texts(taken)).toEqual(["FIRST", "SECOND", "TYPED"]);
    expect(taken.slice(0, 2).map((row) => row.state)).toEqual(["delivering", "delivering"]);
    expect(taken.every((row) => row.queueIndex === undefined && row.queueEntryId === undefined)).toBe(true);
  });

  it.each([
    ["the queue still lists them", QUEUE, []],
    ["they left the queue", EMPTY_QUEUE, carried],
  ])("stand alone for a steer without words of its own, when %s", (_, queue, consumed) => {
    const wordless = accepted("turn/drainAsSteer", "", ["entry-1", "entry-2"]);

    expect(texts(rows(session({ queue }), [wordless], consumed))).toEqual(["FIRST", "SECOND"]);
  });

  it.each<[string, InputItem]>([
    ["an image", { type: "image", mediaType: "image/png", data: "AA==" }],
    ["a file", { type: "file", name: "notes.txt" }],
  ])("stand beside a steer that carries only %s", (_, attachment) => {
    const attached = accepted("turn/drainAsSteer", "", ["entry-1", "entry-2"], [attachment]);

    expect(rows(session({}), [attached]).map((row) => row.id)).toEqual(["queued-1", "queued-2", "steer"]);
  });

  it("leave a steer without words on screen when no row shows what it took", () => {
    const wordless = accepted("turn/drainAsSteer", "", ["entry-1", "entry-2"]);

    expect(rows(session({ queue: EMPTY_QUEUE }), [wordless]).map((row) => row.id)).toEqual(["steer"]);
  });

  it("keep the queue's place and state when the receipt names no entries", () => {
    const unnamed = rows(session({}), [accepted("turn/drainAsSteer", "TYPED", [])]);

    expect(texts(unnamed)).toEqual(["FIRST", "SECOND", "TYPED"]);
    expect(unnamed.slice(0, 2).map((row) => row.state)).toEqual(["queued", "queued"]);
  });

  it("shows a promoted message once, as its own steer", () => {
    const promote = accepted("turn/promoteQueuedAsSteer", "FIRST", ["entry-1"]);

    expect(texts(rows(session({}), [promote])).sort()).toEqual(["FIRST", "SECOND"]);
  });
});
