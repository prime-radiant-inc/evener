// @vitest-environment node

import { expect, test, vi } from "vitest";
import type { InputItem, PendingMutation } from "../../types.gen";
import { type PendingMessagesInput, projectPendingMessages } from "./pendingMessages";
import type { MutationOptimisticRecord, MutationOutboxRecord, MutationRecoveryRecord } from "./records";
import { outboxRecord, recoveryRecord, threadModel } from "./testing";

const identity = (record: { originClientId?: string }): boolean => record.originClientId === undefined;
const NOTHING_SUBMITTED_HERE: ReadonlyMap<string, number> = new Map();

function textInput(text: string): InputItem[] {
  return [{ type: "text", text }];
}

function local(
  id: string,
  method = "turn/queue",
  text = "hello",
  overrides: Partial<MutationOutboxRecord> = {},
): MutationOutboxRecord {
  return outboxRecord({
    clientMutationId: id,
    targetRef: "ref_a",
    method,
    payload: { ref: "ref_a", input: textInput(text), clientMutationId: id },
    optimisticDisplay: { method, input: textInput(text) },
    ...overrides,
  });
}

function accepted(
  id: string,
  method = "turn/start",
  text = "hello",
  overrides: Partial<MutationOptimisticRecord> = {},
): MutationOptimisticRecord {
  const { state: _state, ...base } = local(id, method, text);
  return { ...base, state: "accepted", ...overrides };
}

function recovery(
  id: string,
  kind: MutationRecoveryRecord["recoveryKind"],
  method = "turn/start",
  text = "hello",
  overrides: Partial<MutationRecoveryRecord> = {},
): MutationRecoveryRecord {
  return recoveryRecord({
    ...local(id, method, text),
    recoveryKind: kind,
    ...overrides,
  });
}

function pending(id: string, method: string, text: string, overrides: Partial<PendingMutation> = {}): PendingMutation {
  return {
    clientMutationId: id,
    method,
    input: textInput(text),
    executionState: "accepted",
    projectionState: "pending",
    ...overrides,
  };
}

function project(overrides: Partial<PendingMessagesInput> = {}) {
  return projectPendingMessages({
    ref: "ref_a",
    outbox: [],
    optimistic: [],
    recovery: [],
    model: threadModel(),
    submittedHere: NOTHING_SUBMITTED_HERE,
    isOwnMutationRecord: identity,
    ...overrides,
  });
}

test("a daemon queue row and its local pending row project as one message", () => {
  const countOnly = threadModel({ queue: { revision: 0, depth: 12 } });
  expect(project({ model: countOnly })).toEqual([]);
  expect(project({ outbox: [local("m1")], model: countOnly }).map((row) => row.id)).toEqual(["m1"]);

  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({ outbox: [local("m1")], model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "m1",
    method: "queue",
    state: "queued",
    text: "hello",
    queueIndex: 0,
    queueEntryId: "q1",
  });
});

test("a foreign text+image queue row carries the wire's image count", () => {
  // No local family: another client queued this entry, so the wire's
  // FIFO-aligned imageCounts is the only image evidence the projection
  // can read (#6360). The preview grammar stays silent for a text-bearing
  // entry, so the count must come from the wire field or be lost.
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q_foreign"],
      texts: ["look at this"],
      preview: ["look at this"],
      imageCounts: [2],
    },
  });
  const rows = project({ model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "queue:q_foreign",
    method: "queue",
    text: "look at this",
    imageCount: 2,
  });
});

test("a queue row keeps the daemon's mentions when it merges with the local row", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["hello"],
      preview: ["hello"],
      mentions: [[{ kind: "skill", name: "review", offset: 0 }]],
    },
  });
  const rows = project({ outbox: [local("m1")], model });
  expect(rows[0]?.mentions).toEqual([{ kind: "skill", name: "review", offset: 0 }]);
});

test("a text item's selected mentions survive into the pending row", () => {
  const record = local("m1", "turn/start", "hello", {
    payload: {
      ref: "ref_a",
      input: [{ type: "text", text: "hello", mentions: [{ kind: "command", name: "ship", offset: 0 }] }],
      clientMutationId: "m1",
    },
    optimisticDisplay: {
      method: "turn/start",
      input: [{ type: "text", text: "hello", mentions: [{ kind: "command", name: "ship", offset: 0 }] }],
    },
  });
  const rows = project({ outbox: [record] });
  expect(rows[0]?.mentions).toEqual([{ kind: "command", name: "ship", offset: 0 }]);
});

test("a visible transcript item suppresses its queue row even when the queue snapshot still lists it", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["hello"],
      preview: ["hello"],
    },
    turns: [
      {
        id: "t1",
        status: "inProgress",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "hello", clientMutationId: "m1" }],
      },
    ],
  });
  expect(project({ model })).toEqual([]);
});

test("a message the queue lists again after its transcript item is gone shows again", () => {
  const { queue, pendingMutations } = sharedQueue("m1", "m2");
  const item = { id: "i1", turnId: "t1", type: "userMessage", text: "m1", clientMutationId: "m1" } as const;
  const recorded = threadModel({
    queue,
    pendingMutations,
    turns: [{ id: "t1", status: "inProgress", items: [item] }],
  });
  const deliveredHere = new Set(["m1"]);
  expect(project({ model: recorded, deliveredHere }).map((row) => row.id)).toEqual(["m2"]);
  const returned = threadModel({ queue, pendingMutations });
  expect(project({ model: returned, deliveredHere }).map((row) => row.id)).toEqual(["m1", "m2"]);
});

test("a visible transcript item suppresses its local pending row", () => {
  const model = threadModel({
    turns: [
      {
        id: "t1",
        status: "inProgress",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "hello", clientMutationId: "m1" }],
      },
    ],
  });
  expect(project({ outbox: [local("m1", "turn/start")], model })).toEqual([]);
});

test("a drain's authoritative queueEntryIds suppress the consumed queue rows", () => {
  const model = threadModel({
    queue: {
      depth: 2,
      revision: 4,
      ids: ["q1", "q2"],
      clientMutationIds: ["m1", "m2"],
      texts: ["one", "two"],
      preview: ["one", "two"],
    },
    pendingMutations: [
      pending("m3", "turn/drainAsSteer", "three", {
        queueEntryIds: ["q1", "q2"],
      }),
    ],
  });
  const rows = project({
    model,
    outbox: [local("m3", "turn/drainAsSteer", "three")],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m3", method: "drain", state: "steering" });
  expect(rows[0]!.text).toBe("three");
});

test("a multi-entry drain merges every retained original into one row", () => {
  const drain = local("m3", "turn/drainAsSteer", "three", { queueEntryIds: ["q1", "q2"] });
  const rows = project({
    optimistic: [
      accepted("m1", "turn/queue", "one", { queueEntryIds: ["q1"] }),
      accepted("m2", "turn/queue", "two", { queueEntryIds: ["q2"] }),
    ],
    outbox: [drain],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ method: "drain", state: "sending", text: "three" });
  expect(rows[0]?.queueEntryIds).toEqual(["q1", "q2"]);
});

test("an accepted source retires when a complete snapshot shows its queue entry delivered", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 5, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            type: "userMessage",
            text: "queued",
            clientMutationId: "m1",
          },
        ],
      },
    ],
  });
  const rows = project({
    optimistic: [accepted("m1", "turn/queue", "queued", { queueEntryIds: ["q1"] })],
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
  });
  expect(rows).toEqual([]);
});

test("an accepted source stays until the snapshot is current again", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 5, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "queued", clientMutationId: "m2" }],
      },
    ],
  });
  const rows = project({
    optimistic: [accepted("m1", "turn/queue", "queued", { queueEntryIds: ["q1"] })],
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: false,
  });
  expect(rows).toHaveLength(1);
});

test("a consumed queue row this client never owned stays visible", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
  });
  const rows = project({
    model,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "queue:q1", text: "queued elsewhere", state: "delivering" });
  expect(rows[0]?.queueEntryIds).toEqual(["q1"]);
});

test("a carried consumed row leaves once a current snapshot records the delivery", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "queued elsewhere", clientMutationId: "m9" }],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toEqual([]);
});

test("a carried row stays while the recorded mutation owns no queue entry", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "other", clientMutationId: "other" }],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toHaveLength(1);
});

// A drain or promotion records ITS OWN mutation id, and names the entries it
// owns in pendingMutations. The consumed entry's id never reaches the
// transcript, so ownership is what retires the carried row.
test("a carried row leaves once a recorded mutation owns its queue entry", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [pending("consumer", "turn/promoteQueuedAsSteer", "queued elsewhere", { queueEntryIds: ["q1"] })],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          { id: "i1", turnId: "t1", type: "userMessage", text: "queued elsewhere", clientMutationId: "consumer" },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toEqual([]);
});

// The refused-promote duplicate (the live-hub race Jesse reported): the
// queue drained before the promote's press landed, so the daemon rejected
// the promote (queue index out of range) and its record moved to recovery.
// The drain that won the race DELIVERED the entry: the message is already a
// transcript item. The refused recovery row must not render a second copy
// of delivered content - its payload names the queue entry it tried to
// promote, and a recorded mutation owns that entry.
test("a refused promote does not render when its queue entry is already delivered", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [pending("consumer", "turn/drainAsSteer", "queued text", { queueEntryIds: ["q1"] })],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "queued text", clientMutationId: "consumer" }],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [
      recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
        payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
        recoveryReason: "promote: queue index 0 out of range (depth 0)",
      }),
    ],
  });
  expect(rows).toEqual([]);
});

// The settled state (roborev round 1): the winning drain incorporated, so
// pendingMutations no longer holds the consumer and its entry ownership
// vanished with it. The transcript item that replaced the entry is all the
// proof left, and it speaks in the consumed input's lineage - the entry's
// SOURCE mutation identity, not the promote's. The refused row must stay
// suppressed there too, or the duplicate returns on the next read.
test("a refused promote stays suppressed after its entry's consumer settles", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            type: "userMessage",
            text: "queued text",
            clientMutationId: "consumer",
            conversationInputIds: ["client:m_source"],
          },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [
      recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
        payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
        // The store-produced shape: the promote's optimistic display carries
        // the promoted row's identity beside its input (threads.ts puts it
        // there), not the payload.
        optimisticDisplay: {
          method: "turn/promoteQueuedAsSteer",
          input: textInput("queued text"),
          sourceMutationId: "m_source",
        },
        recoveryReason: "promote: queue index 0 out of range (depth 0)",
      }),
    ],
  });
  expect(rows).toEqual([]);
});

// An edited refused promote is the user's OWN unsent composition
// (compositionRevision above zero): delivery of the ORIGINAL entry must not
// hide it - the row the reader sees is the edited text, not the delivered
// message, and suppressing it would strand the composition with no surface
// at all (roborev round 3, finding 1). The row renders as refused work.
test("an edited refused promote renders its own composition after its entry's source delivery", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            type: "userMessage",
            text: "queued text",
            clientMutationId: "consumer",
            conversationInputIds: ["client:m_source"],
          },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [
      recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
        payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
        optimisticDisplay: {
          method: "turn/promoteQueuedAsSteer",
          input: textInput("queued text"),
          sourceMutationId: "m_source",
        },
        recoveryReason: "promote: queue index 0 out of range (depth 0)",
        // The composer edited the refused row's text after the refusal.
        compositionRevision: 2,
      }),
    ],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "promote:edited:promote:2", state: "refused" });
});

// Normal queue consumption records the source mutation id as the delivered
// userMessage's own clientMutationId, with no conversationInputIds (the
// daemon's Go projection omits lineage for that path). The suppression and
// the retirement evidence must both read THAT shape: the recorded item's own
// identity is the proof the entry delivered (roborev round 5, finding 1).
test("a refused promote suppresses through a recorded item's own mutation id, no lineage needed", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            type: "userMessage",
            text: "queued text",
            // Normal consumption: the source's own id is the item's id. No
            // conversationInputIds.
            clientMutationId: "m_source",
          },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [
      recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
        payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
        optimisticDisplay: {
          method: "turn/promoteQueuedAsSteer",
          input: textInput("queued text"),
          sourceMutationId: "m_source",
        },
        recoveryReason: "promote: queue index 0 out of range (depth 0)",
      }),
    ],
  });
  expect(rows).toEqual([]);
});

// A refused promote whose entry is STILL QUEUED (the index-shift refusal:
// another client removed an earlier entry, so the promote's index no longer
// matches) consumed nothing. The message sits in the daemon's queue, so the
// merged row must be the QUEUE's row - method, state, and controls included -
// or the user's queued message renders as refused work with no Steer, Edit,
// or Remove until something else delivers it (roborev round 8, finding 1).
test("a refused promote whose entry is still queued renders as the queue's row with its controls", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 9,
      ids: ["q1"],
      clientMutationIds: ["m_source"],
      texts: ["queued text"],
      preview: ["queued text"],
    },
    pendingMutations: [],
    turns: [],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [
      recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
        payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
        optimisticDisplay: {
          method: "turn/promoteQueuedAsSteer",
          input: textInput("queued text"),
          sourceMutationId: "m_source",
        },
        recoveryReason: "promote: queue index 0 out of range (depth 1)",
      }),
    ],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "promote",
    method: "queue",
    state: "queued",
    queueIndex: 0,
    queueEntryId: "q1",
  });
});

// Two distinct refused promotions of the same still-queued entry - two tabs
// steering during the same index shift - leave two recoveries. The queue's
// presentation must win for BOTH: each unedited recovery merges into the
// queue row, and neither may render as a second refused row (roborev round
// 10, finding 1).
test("two refused promotions of one still-queued entry leave one queue row, not a refused twin", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 9,
      ids: ["q1"],
      clientMutationIds: ["m_source"],
      texts: ["queued text"],
      preview: ["queued text"],
    },
    pendingMutations: [],
    turns: [],
  });
  const refusedPromote = (id: string) =>
    recovery(id, "rejected", "turn/promoteQueuedAsSteer", "queued text", {
      payload: { ref: "ref_a", clientMutationId: id, index: 0, expectedEntryId: "q1" },
      optimisticDisplay: {
        method: "turn/promoteQueuedAsSteer",
        input: textInput("queued text"),
        sourceMutationId: "m_source",
      },
      recoveryReason: "promote: queue index 0 out of range (depth 1)",
    });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    recovery: [refusedPromote("promote_a"), refusedPromote("promote_b")],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    method: "queue",
    state: "queued",
    queueIndex: 0,
    queueEntryId: "q1",
  });
});

test("a carried row stays while its recorded owner is still only pending", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [pending("consumer", "turn/promoteQueuedAsSteer", "queued elsewhere", { queueEntryIds: ["q1"] })],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "consumer",
    displayId: "m9",
    text: "queued elsewhere",
    displayText: "queued elsewhere",
  });
});

// An older daemon promotes without queueEntryIds, so the pending mutation
// cannot name the entry it consumed. The recorded item's lineage is the only
// remaining proof, and it speaks in conversation INPUT ids: the daemon derives
// them from the client mutation that produced the entry. Comparing them
// against the queue ENTRY id matches nothing and leaves a duplicate row.
test("a carried row leaves on lineage alone when the promotion names no queue entry", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            // The daemon records a promotion as steering with source "user";
            // SteeringItem renders that through UserMessageView, so it is a
            // visible replacement just as a userMessage item is.
            type: "steering",
            source: "user",
            text: "queued elsewhere",
            clientMutationId: "consumer",
            conversationInputIds: ["client:m9"],
          },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toEqual([]);
});

// A canceled message is never recorded. The daemon reports it in the
// provenance state's retiredInputs, which is the only durable evidence the
// row has that nothing more will arrive.
test("a carried row leaves once the daemon retires its input", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    conversationProvenance: {
      version: 1,
      authoritative: true,
      revision: 2,
      instanceId: "inc-1",
      admittedInputs: [],
      retiredInputs: ["client:m9"],
      frontiers: [],
    },
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "canceled elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toEqual([]);
});

test("a carried row stays while the daemon has retired a different input", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    conversationProvenance: {
      version: 1,
      authoritative: true,
      revision: 2,
      instanceId: "inc-1",
      admittedInputs: [],
      retiredInputs: ["client:other"],
      frontiers: [],
    },
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "queued elsewhere",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows).toHaveLength(1);
});

// A session with any earlier turn already has transcript identities. Hiding a
// source row must depend on THIS message's identity being visible, not on the
// model having some transcript at all: a message cancelled by another client
// is never recorded, and the weak rule deleted it on the strength of an
// unrelated turn.
test("an unrelated earlier turn does not make a canceled queue row look delivered", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "turn_earlier",
        status: "completed",
        items: [
          {
            id: "i_earlier",
            turnId: "turn_earlier",
            type: "userMessage",
            text: "earlier",
            clientMutationId: "unrelated",
          },
        ],
      },
    ],
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    optimistic: [accepted("canceled-elsewhere", "turn/queue", "gone", { queueEntryIds: ["q1"] })],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "canceled-elsewhere", text: "gone" });
});

// Stop cancels an unattempted queue row, but the daemon leaves the entry in
// its queue. Taking the queue's state for the merged row rendered the canceled
// message as "Queued, sends when this turn ends" with actions that no longer
// apply, so the local terminal state has to win.
test("a queue row canceled by Stop keeps its canceled state while the daemon still lists it", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 7,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["stopped"],
      preview: ["stopped"],
    },
  } as Parameters<typeof threadModel>[0]);
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    optimistic: [accepted("m1", "turn/queue", "stopped", { queueEntryIds: ["q1"] })],
    // Stop leaves the outbox row behind in the canceled state; the optimistic
    // accepted copy is what the daemon already reflected.
    outbox: [local("m1", "turn/queue", "stopped", { state: "canceled", queueEntryIds: ["q1"] })],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", state: "canceled" });
});

test("an accepted source stays while the daemon still projects its queue entry", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 5, ids: [] },
    pendingMutations: [pending("m2", "turn/promoteQueuedAsSteer", "queued", { queueEntryIds: ["q1"] })],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "other", clientMutationId: "m3" }],
      },
    ],
  });
  const rows = project({
    optimistic: [accepted("m1", "turn/queue", "queued", { queueEntryIds: ["q1"] })],
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]?.queueEntryIds).toContain("q1");
});

test.each(["turn/promoteQueuedAsSteer", "turn/drainAsSteer"])(
  "an accepted %s keeps its own row after consuming a queue entry",
  (method) => {
    const model = threadModel({
      queue: { depth: 0, revision: 5, ids: [] },
      pendingMutations: [],
      turns: [
        {
          id: "t1",
          status: "completed",
          items: [{ id: "i1", turnId: "t1", type: "userMessage", text: "other", clientMutationId: "m3" }],
        },
      ],
    });
    const rows = project({
      optimistic: [accepted("m2", method, "consuming", { queueEntryIds: ["q1"] })],
      model,
      mutationStateAuthoritative: true,
      mutationSnapshotCurrent: true,
    });
    expect(rows).toHaveLength(1);
    expect(rows[0]?.id).toBe("m2");
  },
);

test("a promote row suppresses its queue entry", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 3,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["the message"],
      preview: ["the message"],
    },
    pendingMutations: [
      pending("m2", "turn/promoteQueuedAsSteer", "the message", {
        queueEntryIds: ["q1"],
      }),
    ],
  });
  const rows = project({
    model,
    outbox: [local("m2", "turn/promoteQueuedAsSteer", "the message")],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m2", method: "promote", state: "steering" });

  // The queue frame can precede the write that adds its entry id to the
  // accepted source. Its wire id still proves which message is promoted.
  const source = accepted("m1", "turn/queue", "the message", { createdAt: 1 });
  const withSource = project({ model, optimistic: [source] });
  expect(withSource).toHaveLength(1);
  expect(withSource[0]).toMatchObject({ id: "m1", method: "promote", state: "steering" });

  const consumedQueueEntries = [
    {
      entryId: "q1",
      clientMutationId: "m1",
      text: "the message",
      textComplete: true,
      imageCount: 0,
      skillNames: [],
      commandNames: [],
    },
  ];
  const consumed = project({
    model: { ...model, queue: { depth: 0, revision: 4, ids: [] } },
    optimistic: [source],
    consumedQueueEntries,
  });
  expect(consumed).toHaveLength(1);
  expect(consumed[0]).toMatchObject({ id: "m1", method: "promote", state: "steering" });
  const settledSource = project({
    model: { ...model, queue: { depth: 0, revision: 4, ids: [] } },
    consumedQueueEntries,
  });
  expect(settledSource).toHaveLength(1);
  expect(settledSource[0]).toMatchObject({ id: "m2", displayId: "m1", method: "promote" });

  const refreshedModel = { ...model, queue: { depth: 0, revision: 4, ids: [] } };
  for (const previousMessages of [rows, withSource, consumed, settledSource]) {
    const refreshedInput = { model: refreshedModel, previousMessages };
    const refreshed = project(refreshedInput);
    expect(refreshed).toHaveLength(1);
    expect(refreshed[0]).toMatchObject({ id: "m2", displayId: "m1", method: "promote" });

    const retainedSource = project({ ...refreshedInput, optimistic: [source] });
    expect(retainedSource).toHaveLength(1);
    expect(retainedSource[0]).toMatchObject({ id: "m1", displayId: "m1", method: "promote" });

    expect(project({ ...refreshedInput, model: { ...refreshedModel, pendingMutations: [] } })).toHaveLength(0);
    const otherSession = {
      ...refreshedInput,
      previousMessages: previousMessages.map((row) => ({ ...row, ref: "ref_other" })),
    };
    expect(project(otherSession)[0]?.displayId).toBeUndefined();
  }
});

test("an accepted send with no daemon pending entry and no visible item stays as a delivering row", () => {
  const rows = project({ optimistic: [accepted("m1")] });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", state: "delivering", text: "hello" });
});

test("two messages with identical text stay two rows", () => {
  const rows = project({ outbox: [local("m1", "turn/start"), local("m2", "turn/start")] });
  expect(rows.map((row) => row.id)).toEqual(["m1", "m2"]);
});

test("a legacy queue row without clientMutationIds merges with the pending mutation by queue entry id", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
    pendingMutations: [pending("m1", "turn/queue", "hello", { queueEntryIds: ["q1"] })],
  });
  const rows = project({ model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", method: "queue", state: "queued", queueIndex: 0 });
});

test("a queue row with no mutation identity still renders once", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({ model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "queue:q1",
    method: "queue",
    state: "queued",
    queueIndex: 0,
    textComplete: true,
  });
});

test("a legacy queue row with no texts array keeps its preview but is not editable", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: undefined,
      preview: ["truncated…"],
    },
  });
  const rows = project({ model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "queue:q1", text: "truncated…", textComplete: false });
});

test("a legacy queue row with complete text merges with its one local queue row", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({
    model,
    outbox: [
      local("m1", "turn/queue", "hello", {
        optimisticDisplay: {
          method: "turn/queue",
          input: [{ type: "text", text: "hello", mentions: [{ kind: "skill", name: "review", offset: 0 }] }],
        },
      }),
    ],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", text: "hello", queueEntryId: "q1" });
  expect(rows[0]?.mentions).toEqual([{ kind: "skill", name: "review", offset: 0 }]);
});

test("a Stop-canceled local row does not absorb an identical legacy queue row", () => {
  const canceled = local("m1", "turn/queue", "same", { state: "canceled", attempted: false });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: ["same"],
      preview: ["same"],
    },
  });
  const rows = project({ model, outbox: [canceled] });
  expect(rows).toHaveLength(2);
  expect(rows.some((row) => row.id === "m1" && row.state === "canceled")).toBe(true);
  expect(rows.some((row) => row.queueEntryId === "q1")).toBe(true);
});

test("a preview-only legacy row keeps its named skill marker", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      texts: undefined,
      preview: ["[1 skill]"],
      skillNames: [["pkg:probe"]],
    },
  });
  const rows = project({ model });
  expect(rows[0]?.displayText).toBe("[skill: pkg:probe]");
  expect(rows[0]?.textComplete).toBe(false);
});

test("a legacy queue preview never merges with a different full local text", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      texts: undefined,
      preview: ["hello"],
    },
  });
  const rows = project({ model, outbox: [local("m1", "turn/queue", "hello world")] });
  expect(rows.map((row) => row.id).sort()).toEqual(["m1", "queue:q1"]);
});

test("two identical legacy queue rows pair with two local rows in order", () => {
  const model = threadModel({
    queue: {
      depth: 2,
      revision: 2,
      ids: ["q1", "q2"],
      texts: ["hello", "hello"],
      preview: ["hello", "hello"],
    },
  });
  const rows = project({
    model,
    outbox: [local("m1", "turn/queue", "hello"), local("m2", "turn/queue", "hello")],
  });
  expect(rows).toHaveLength(2);
  expect(rows.map((row) => row.id).sort()).toEqual(["m1", "m2"]);
  expect(rows.every((row) => row.queueEntryId !== undefined)).toBe(true);
});

test("a queue row whose literal text is the image placeholder stays text-bearing", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      texts: ["[image]"],
      preview: ["[image]"],
    },
  });
  const rows = project({ model });
  expect(rows).toHaveLength(1);
  // The message is ordinary text a user can still Edit, not an image-bearing
  // row the Edit rule refuses.
  expect(rows[0]).toMatchObject({ state: "queued", text: "[image]", imageCount: 0, textComplete: true });
});

test("a legacy queue row merges with an accepted local copy", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({ model, optimistic: [accepted("m1", "turn/queue", "hello")] });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", state: "queued", queueEntryId: "q1" });
  expect(rows[0]?.optimistic).toBeDefined();
});

test("a legacy queue row merges with a blocked local row", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({
    model,
    outbox: [local("m1", "turn/queue", "hello", { state: "blockedUnknown" })],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", state: "queued", queueEntryId: "q1" });
});

test("a legacy row with the same text but different image content stays separate", () => {
  const input: InputItem[] = [
    { type: "text", text: "hello" },
    { type: "image", mediaType: "image/png", data: "AAAA" },
  ];
  const record = outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/queue", input },
  });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({ model, outbox: [record] });
  expect(rows.map((row) => row.id).sort()).toEqual(["m1", "queue:q1"]);
});

test("a retargeted Stop-canceled row stays visible under the displayed ref", () => {
  const record = local("m1", "turn/start", "hello", {
    state: "canceled",
    targetRef: "ref_b",
    displayedRef: "ref_a",
  });
  const rows = project({ outbox: [record] });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", ref: "ref_a", state: "canceled", text: "hello" });
});

test.each([
  ["before", 1],
  ["after", 3],
])("a reopened send's row carries the live record when its retired copy sorts %s it", (_order, retiredSequence) => {
  const retired = local("m_wire", "turn/start", "hello", { state: "superseded", intentSequence: retiredSequence });
  const live = local("m_live", "turn/start", "hello", {
    state: "blockedUnknown",
    intentSequence: 2,
    payload: { ref: "ref_a", input: textInput("hello"), clientMutationId: "m_wire" },
  });
  const outbox = [retired, live].sort((left, right) => left.intentSequence - right.intentSequence);
  const rows = project({ outbox });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m_wire", state: "uncertain", intentSequence: 2 });
  expect(rows[0]?.outbox?.clientMutationId).toBe("m_live");
});

test("a Retry-minted row is suppressed by its wire id", () => {
  const record = local("fresh", "turn/start", "hello", {
    payload: { ref: "ref_a", input: textInput("hello"), clientMutationId: "m1" },
  });
  expect(project({ outbox: [record], deliveredHere: new Set(["m1"]) })).toEqual([]);
});

test("a Retry-minted row merges with its wire-id queue row", () => {
  const record = local("fresh", "turn/start", "hello", {
    payload: { ref: "ref_a", input: textInput("hello"), clientMutationId: "m1" },
  });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  const rows = project({ outbox: [record], model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", text: "hello", queueEntryId: "q1" });
});

test("durable local and recovery states map to their pending states", () => {
  const rows = project({
    outbox: [
      local("m1", "turn/start", "waiting", { state: "submitting", attempted: false }),
      local("m2", "turn/start", "sending", { state: "submitting", attempted: true }),
      local("m3", "turn/start", "uncertain", { state: "blockedUnknown" }),
      local("m4", "turn/start", "canceled", { state: "canceled" }),
      local("m7", "turn/interrupt", "", { state: "blockedUnknown" }),
      local("m8", "turn/cancelQueued", "", { state: "blockedUnknown" }),
      local("m9", "turn/interrupt", "", { state: "canceled" }),
      local("m10", "turn/cancelQueued", "", { state: "canceled" }),
    ],
    recovery: [recovery("m5", "rejected"), recovery("m6", "orphaned")],
  });
  expect(Object.fromEntries(rows.map((row) => [row.id, row.state]))).toEqual({
    m1: "waiting",
    m2: "sending",
    m3: "uncertain",
    m4: "canceled",
    m5: "refused",
    m6: "orphaned",
    m7: "uncertain",
    m8: "uncertain",
    m9: "canceled",
    m10: "canceled",
  });
});

test("an edited recovery survives delivery of the attempt it was edited from", () => {
  const edited = recovery("m1", "rejected", "turn/start", "edited request", {
    compositionRevision: 1,
    composerText: "edited request",
  });
  const rows = project({ recovery: [edited], transcriptIds: new Set(["m1"]) });
  expect(rows).toHaveLength(1);
  expect(rows[0]?.text).toBe("edited request");
});

test("an edited recovery does not attach itself to the original authoritative row", () => {
  const original = local("m1", "turn/start", "original");
  const edited = recovery("m1", "rejected", "turn/start", "edited", { compositionRevision: 1 });
  const rows = project({ outbox: [original], recovery: [edited] });
  expect(rows).toHaveLength(2);
  expect(rows.find((row) => row.id === "m1")?.recovery).toBeUndefined();
  expect(rows.find((row) => row.recovery !== undefined)?.id).not.toBe("m1");
});

test("an edited recovery's text does not become the queued original's content", () => {
  const original = local("m1", "turn/queue", "original");
  const edited = recovery("m1", "rejected", "turn/queue", "edited", { compositionRevision: 1 });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["daemon"],
      preview: ["daemon"],
    },
  });
  const rows = project({ model, outbox: [original], recovery: [edited] });
  const originalRow = rows.find((row) => row.id === "m1");
  expect(originalRow?.text).toBe("original");
  expect(originalRow?.recovery).toBeUndefined();
});

test("a confirmed queue entry joins a later promotion to the same row", () => {
  const original = accepted("m1", "turn/queue", "queued", { queueEntryIds: ["q1"] });
  const model = threadModel({
    queue: { depth: 0, revision: 2 },
    pendingMutations: [pending("m2", "turn/promoteQueuedAsSteer", "queued", { queueEntryIds: ["q1"] })],
  });
  const rows = project({ optimistic: [original], model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", method: "promote", state: "steering", text: "queued" });
});

test("a canceled promotion keeps its own row instead of merging with its expected queue entry", () => {
  const promote = local("m2", "turn/promoteQueuedAsSteer", "steering", {
    state: "canceled",
    payload: {
      ref: "ref_a",
      input: textInput("steering"),
      clientMutationId: "m2",
      expectedEntryId: "q1",
    },
  });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["queued"],
      preview: ["queued"],
    },
  });
  const rows = project({ outbox: [promote], model });
  expect(rows).toHaveLength(2);
  expect(rows.find((row) => row.id === "m1")).toMatchObject({ state: "queued", queueEntryId: "q1" });
  expect(rows.find((row) => row.id === "m2")).toMatchObject({ state: "canceled" });
  expect(rows.find((row) => row.id === "m2")?.outbox).toBeDefined();
});

test("an in-flight promotion shows once in place of the queue row it expects", () => {
  const promote = local("m2", "turn/promoteQueuedAsSteer", "steering", {
    payload: {
      ref: "ref_a",
      input: textInput("steering"),
      clientMutationId: "m2",
      expectedEntryId: "q1",
    },
  });
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["queued"],
      preview: ["queued"],
    },
  });
  const rows = project({ outbox: [promote], model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m2", method: "promote", queueEntryId: "q1" });
  expect(rows[0]?.queueEntryIds).toEqual(["q1"]);
});

test.each([
  { method: "turn/cancelQueued", control: "cancel", transcriptIds: new Set(["m1"]) },
  { method: "thread/clear", control: "clear", transcriptIds: new Set<string>() },
])("a refused $method stays visible as a control failure", ({ method, control, transcriptIds }) => {
  const failed = recovery("m1", "rejected", method, "", {
    recoveryReason: "the queue moved",
  });
  const rows = project({ recovery: [failed], transcriptIds });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    state: "refused",
    interrupt: true,
    controlFailure: control,
    reason: "the queue moved",
  });
});

test("a queue resting after Stop projects as held", () => {
  const model = threadModel({
    status: { type: "idle" },
    queue: {
      depth: 1,
      revision: 2,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: ["hello"],
      preview: ["hello"],
    },
  });
  expect(project({ model })).toMatchObject([{ id: "m1", state: "held" }]);
});

test("a contentless drain keeps a nonempty display fallback", () => {
  const drain = local("m1", "turn/drainAsSteer", "", {
    payload: { ref: "ref_a", expectedQueueRevision: 1, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/drainAsSteer", input: [] },
  });
  const rows = project({ outbox: [drain] });
  expect(rows[0]?.displayText).toBe("[queued messages]");
});

test("image bytes and selections survive into the pending row", () => {
  const input: InputItem[] = [
    { type: "text", text: "look" },
    { type: "image", mediaType: "image/png", data: "AAAA", name: "a.png" },
    { type: "skill", name: "pkg:probe" },
    { type: "command", name: "compact" },
  ];
  const record = outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/start", input },
  });
  const rows = project({ outbox: [record] });
  expect(rows[0]).toMatchObject({
    text: "look",
    displayText: "look [skill: pkg:probe] [command: compact]",
    images: [{ src: "data:image/png;base64,AAAA", name: "a.png" }],
    skillNames: ["pkg:probe"],
    commandNames: ["compact"],
  });
});

test("a skill-only row displays its marker while keeping the raw text empty", () => {
  const input: InputItem[] = [{ type: "skill", name: "pkg:probe" }];
  const record = outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/start", input },
  });
  const rows = project({ outbox: [record] });
  expect(rows[0]).toMatchObject({
    text: "",
    displayText: "[skill: pkg:probe]",
    skillNames: ["pkg:probe"],
  });
});

test("a delivered identity recorded earlier cannot resurrect after a bounded read drops the item", () => {
  expect(project({ outbox: [local("m1", "turn/start")], deliveredHere: new Set(["m1"]) })).toEqual([]);
});

test("authoritative pending input replaces the local preview for the same identity", () => {
  const model = threadModel({ pendingMutations: [pending("m1", "turn/steer", "new")] });
  const rows = project({ outbox: [local("m1", "turn/steer", "old")], model });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "m1", text: "new", state: "steering" });
});

function dehydratedImageRecord(id = "m1"): MutationOutboxRecord {
  const input: InputItem[] = [
    { type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "1", size: "4" } },
  ];
  return outboxRecord({
    clientMutationId: id,
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input, clientMutationId: id },
    optimisticDisplay: { method: "turn/queue", input },
    attachments: [
      { presentationId: "p1", marker: 1, name: "shot.png", mediaType: "image/png", kind: "image", size: 4 },
    ],
  });
}

test("dehydrated image previews resolve through the injected resolver without DOM globals", () => {
  const createObjectURL = vi.spyOn(URL, "createObjectURL");
  try {
    const rows = project({
      outbox: [dehydratedImageRecord()],
      resolveAttachmentPreviewUrl: (attachment) => `blob:${attachment.presentationId}`,
    });
    expect(createObjectURL).not.toHaveBeenCalled();
    expect(rows[0]).toMatchObject({
      images: [{ src: "blob:p1", name: "shot.png" }],
      imageCount: 1,
    });
  } finally {
    createObjectURL.mockRestore();
  }
});

test("a promoted image resolves its preview from the attachment identity it names", () => {
  // A promoted row carries no attachment table for a queue row staged on
  // another client: the item's own identity names the bytes its preview came
  // from, and the host resolves that same URL again.
  const input: InputItem[] = [
    {
      type: "image",
      mediaType: "image/png",
      name: "shot.png",
      metadata: { marker: "1", attachmentRefId: "p1", contentSha: "sha" },
    },
  ];
  const record = outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/promoteQueuedAsSteer",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/promoteQueuedAsSteer", input },
  });

  const rows = project({
    outbox: [record],
    resolveAttachmentPreviewUrl: (attachment) => `blob:${attachment.presentationId}`,
  });

  expect(rows[0]?.images).toEqual([{ src: "blob:p1", name: "shot.png", attachmentRefId: "p1", contentSha: "sha" }]);
});

test("a projection without a resolver is never poisoned by an earlier preview URL", () => {
  // The same record object (and so the same input array reference) reaches all
  // three calls: only a per-call cache recomputes the preview instead of
  // replaying the first call's resolved URL.
  const record = dehydratedImageRecord();
  const resolved = project({ outbox: [record], resolveAttachmentPreviewUrl: () => "blob:first" });
  const unresolved = project({ outbox: [record] });
  const rotated = project({ outbox: [record], resolveAttachmentPreviewUrl: () => "blob:rotated" });
  expect(resolved[0]?.images.map((image) => image.src)).toEqual(["blob:first"]);
  expect(unresolved[0]?.images).toEqual([]);
  expect(unresolved[0]?.imageCount).toBe(1);
  expect(rotated[0]?.images.map((image) => image.src)).toEqual(["blob:rotated"]);
});

function fileAndImageRecord(): MutationOutboxRecord {
  const input: InputItem[] = [
    { type: "file", name: "report.pdf", mediaType: "application/pdf", metadata: { marker: "1", size: "2048" } },
    { type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "2", size: "4" } },
  ];
  return outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/queue", input },
    attachments: [
      { presentationId: "f1", marker: 1, name: "report.pdf", mediaType: "application/pdf", kind: "file", size: 2048 },
      { presentationId: "i2", marker: 2, name: "shot.png", mediaType: "image/png", kind: "image", size: 4 },
    ],
  });
}

test("a daemon pending input is enriched from the local record's attachments by marker", () => {
  const daemonInput: InputItem[] = [
    { type: "file", name: "report.pdf", mediaType: "application/pdf", metadata: { marker: "1" } },
    { type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "2" } },
  ];
  const model = threadModel({ pendingMutations: [pending("m1", "turn/queue", "", { input: daemonInput })] });
  const rows = project({
    outbox: [fileAndImageRecord()],
    model,
    resolveAttachmentPreviewUrl: (attachment) => `blob:${attachment.presentationId}`,
  });
  expect(rows[0]).toMatchObject({
    files: [{ name: "report.pdf", mediaType: "application/pdf", size: 2048, marker: 1 }],
    fileCount: 1,
    imageCount: 1,
    images: [{ src: "blob:i2", name: "shot.png" }],
  });
});

test("a daemon pending input without markers falls back to attachment order", () => {
  const daemonInput: InputItem[] = [
    { type: "file", name: "report.pdf", mediaType: "application/pdf" },
    { type: "image", mediaType: "image/png", name: "shot.png" },
  ];
  const model = threadModel({ pendingMutations: [pending("m1", "turn/queue", "", { input: daemonInput })] });
  const rows = project({
    outbox: [fileAndImageRecord()],
    model,
    resolveAttachmentPreviewUrl: (attachment) => `blob:${attachment.presentationId}`,
  });
  expect(rows[0]).toMatchObject({
    files: [{ name: "report.pdf", size: 2048, marker: 1 }],
    fileCount: 1,
    images: [{ src: "blob:i2" }],
  });
});

test("a file-only pending row renders a file placeholder and carries its files", () => {
  const input: InputItem[] = [
    { type: "file", name: "notes.txt", mediaType: "text/plain", metadata: { marker: "1", size: "12" } },
  ];
  const record = outboxRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/queue",
    payload: { ref: "ref_a", input, clientMutationId: "m1" },
    optimisticDisplay: { method: "turn/queue", input },
    attachments: [
      { presentationId: "f1", marker: 1, name: "notes.txt", mediaType: "text/plain", kind: "file", size: 12 },
    ],
  });
  const rows = project({ outbox: [record] });
  expect(rows[0]).toMatchObject({
    text: "",
    displayText: "[file]",
    files: [{ name: "notes.txt", mediaType: "text/plain", size: 12, marker: 1 }],
    fileCount: 1,
  });
});

test("a daemon-supplied file pending input carries its attachment reference and content hash", () => {
  const input: InputItem[] = [
    {
      type: "file",
      name: "notes.txt",
      mediaType: "text/plain",
      path: "/scratch/uploads/notes.txt",
      metadata: { marker: "1", size: "5", sha: "abc123" },
    },
  ];
  const model = threadModel({ pendingMutations: [pending("m1", "turn/queue", "", { input })] });
  const rows = project({ model });
  expect(rows[0]).toMatchObject({
    files: [
      {
        name: "notes.txt",
        mediaType: "text/plain",
        size: 5,
        marker: 1,
        path: "/scratch/uploads/notes.txt",
        sha: "abc123",
      },
    ],
    fileCount: 1,
  });
});

test("a queue row carries the wire's FIFO-aligned file count", () => {
  const model = threadModel({
    queue: {
      depth: 1,
      revision: 1,
      ids: ["q1"],
      clientMutationIds: ["m1"],
      texts: [""],
      preview: ["[file]"],
      fileCounts: [2],
    },
  });
  const rows = project({ model });
  expect(rows[0]).toMatchObject({ id: "m1", fileCount: 2, displayText: "[2 files]" });
});

test("a carried consumed row keeps its file count and placeholder", () => {
  const model = threadModel({ queue: { depth: 0, revision: 6, ids: [] }, pendingMutations: [] });
  const rows = project({
    model,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m9",
        text: "",
        textComplete: true,
        imageCount: 0,
        fileCount: 2,
        skillNames: [],
        commandNames: [],
      },
    ],
  });
  expect(rows[0]).toMatchObject({ fileCount: 2, displayText: "[2 files]" });
});

test("a refused promote keeps the carried in-progress row while the handoff is unresolved", () => {
  const model = threadModel({ queue: { depth: 0, revision: 6, ids: [] }, pendingMutations: [], turns: [] });
  const consumedQueueEntries = [
    {
      entryId: "q1",
      clientMutationId: "m_source",
      text: "queued text",
      textComplete: true,
      imageCount: 0,
      skillNames: [],
      commandNames: [],
    },
  ];
  const refused = recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
    payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
    optimisticDisplay: {
      method: "turn/promoteQueuedAsSteer",
      input: textInput("queued text"),
      sourceMutationId: "m_source",
    },
    recoveryReason: "promote: queue index 0 out of range (depth 0)",
  });
  const base = {
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries,
  };

  const carried = project(base);
  expect(carried).toHaveLength(1);
  expect(carried[0]).toMatchObject({
    id: "queue:q1",
    displayId: "m_source",
    method: "queue",
    state: "delivering",
  });

  const withRefused = project({ ...base, recovery: [refused] });
  expect(withRefused).toHaveLength(1);
  expect(withRefused[0]).toMatchObject({
    displayId: "m_source",
    method: "queue",
    state: "delivering",
  });
  expect(withRefused[0]?.recovery).toBeUndefined();

  const recordedModel = threadModel({
    queue: { depth: 0, revision: 7, ids: [] },
    pendingMutations: [],
    turns: [
      {
        id: "t1",
        status: "completed",
        items: [
          {
            id: "i1",
            turnId: "t1",
            type: "userMessage",
            text: "queued text",
            clientMutationId: "m_source",
            conversationInputIds: ["client:m_source"],
          },
        ],
      },
    ],
  });
  expect(
    project({
      model: recordedModel,
      mutationStateAuthoritative: true,
      mutationSnapshotCurrent: true,
      consumedQueueEntries,
      recovery: [refused],
    }),
  ).toEqual([]);
});

test("a refused promote for a removed entry still renders its refusal", () => {
  const model = threadModel({
    queue: { depth: 0, revision: 6, ids: [] },
    pendingMutations: [],
    turns: [],
    conversationProvenance: {
      version: 1,
      authoritative: true,
      revision: 2,
      instanceId: "inc-1",
      admittedInputs: [],
      retiredInputs: ["client:m_source"],
      frontiers: [],
    },
  });
  const refused = recovery("promote", "rejected", "turn/promoteQueuedAsSteer", "queued text", {
    payload: { ref: "ref_a", clientMutationId: "promote", index: 0, expectedEntryId: "q1" },
    optimisticDisplay: {
      method: "turn/promoteQueuedAsSteer",
      input: textInput("queued text"),
      sourceMutationId: "m_source",
    },
    recoveryReason: "promote: queue index 0 out of range (depth 0)",
  });
  const rows = project({
    model,
    mutationStateAuthoritative: true,
    mutationSnapshotCurrent: true,
    consumedQueueEntries: [
      {
        entryId: "q1",
        clientMutationId: "m_source",
        text: "queued text",
        textComplete: true,
        imageCount: 0,
        skillNames: [],
        commandNames: [],
      },
    ],
    recovery: [refused],
  });
  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({ id: "promote", method: "promote", state: "refused" });
});

// A queue two clients write into: entry `q_<id>` for each message, in the order
// the session runs them.
function sharedQueue(...ids: string[]) {
  return {
    queue: {
      depth: ids.length,
      revision: 1,
      ids: ids.map((id) => `q_${id}`),
      clientMutationIds: ids,
      texts: ids,
      preview: ids,
    },
    pendingMutations: ids.map((id) => pending(id, "turn/queue", id, { queueEntryIds: [`q_${id}`] })),
  };
}

test("queued rows follow the session's queue, whichever client wrote them", () => {
  const order = ["m22", "m23", "m25", "m24", "m26", "m29", "m30", "m31", "m32"];
  const model = threadModel(sharedQueue(...order));
  const optimistic = ["m31", "m24", "m30"].map((id) =>
    accepted(id, "turn/queue", id, { createdAt: Number(id.slice(1)), queueEntryIds: [`q_${id}`] }),
  );
  expect(project({ model, optimistic }).map((row) => row.id)).toEqual(order);
  // The same holds once a read has settled the durable copies away.
  const submittedHere = new Map([
    ["m24", 24],
    ["m30", 30],
    ["m31", 31],
  ]);
  expect(project({ model, submittedHere }).map((row) => row.id)).toEqual(order);
});

test("a row outside the queue stands around it by when it was written", () => {
  // Time and queue position disagree here (own2 was written before own1), so
  // only a position shared by every comparison yields one order.
  const model = threadModel(sharedQueue("foreign1", "own1", "foreign2", "own2", "foreign3"));
  const optimistic = [
    accepted("own1", "turn/queue", "own1", { createdAt: 40 }),
    accepted("own2", "turn/queue", "own2", { createdAt: 20 }),
  ];
  const outbox = [
    local("unsent", "turn/queue", "unsent", { createdAt: 60, attempted: false }),
    local("before", "turn/start", "before", { createdAt: 10, state: "blockedUnknown" }),
  ];
  const refused = [recovery("refused", "rejected", "turn/queue", "refused", { createdAt: 50 })];
  const expected = ["foreign1", "before", "own1", "foreign2", "own2", "foreign3", "refused", "unsent"];
  expect(project({ model, optimistic, outbox, recovery: refused }).map((row) => row.id)).toEqual(expected);
  expect(
    project({
      model,
      optimistic: [...optimistic].reverse(),
      outbox: [...outbox].reverse(),
      recovery: refused,
    }).map((row) => row.id),
  ).toEqual(expected);
});

test("a promotion in flight does not pull an unsent row into the queue", () => {
  // The promotion's time is the press, not when its message was written.
  const model = threadModel(sharedQueue("own", "foreign1", "foreign2"));
  const rows = project({
    model,
    outbox: [
      local("own", "turn/queue", "own", { createdAt: 10 }),
      local("unsent", "turn/queue", "unsent", { createdAt: 20, attempted: false }),
      local("promote", "turn/promoteQueuedAsSteer", "foreign1", {
        createdAt: 30,
        payload: { ref: "ref_a", input: textInput("foreign1"), expectedEntryId: "q_foreign1" },
        queueEntryIds: ["q_foreign1"],
      }),
    ],
  });
  expect(rows.map((row) => row.queueEntryId ?? row.id)).toEqual(["q_own", "q_foreign1", "q_foreign2", "unsent"]);
});

test("a message the session has taken stands ahead of its queue", () => {
  const { queue, pendingMutations } = sharedQueue("foreign2", "own2");
  const consumed = (id: string) => ({
    entryId: `q_${id}`,
    clientMutationId: id,
    text: id,
    textComplete: true,
    imageCount: 0,
    skillNames: [],
    commandNames: [],
  });
  const own2 = accepted("own2", "turn/queue", "own2", { createdAt: 20 });
  // Consumed from the queue: this client's own message and another client's.
  const carried = project({
    model: threadModel({ queue, pendingMutations }),
    optimistic: [own2, accepted("own1", "turn/queue", "own1", { createdAt: 30 })],
    consumedQueueEntries: [consumed("foreign1"), consumed("own1")],
  });
  expect(carried.map((row) => row.id)).toEqual(["own1", "queue:q_foreign1", "foreign2", "own2"]);
  // Named by the session as claimed, or as a steer that consumed its entry.
  const taken = project({
    model: threadModel({
      queue,
      pendingMutations: [
        ...pendingMutations,
        pending("send", "turn/start", "send", { executionState: "claimed" }),
        pending("promote", "turn/promoteQueuedAsSteer", "foreign1", { queueEntryIds: ["q_foreign1"] }),
      ],
    }),
    optimistic: [own2],
    submittedHere: new Map([["send", 40]]),
  });
  expect(taken.map((row) => row.id)).toEqual(["send", "promote", "foreign2", "own2"]);
  // Accepted, but not in a queue frame yet: nothing says it left the queue.
  const arriving = project({
    model: threadModel({ queue, pendingMutations }),
    optimistic: [own2, accepted("own3", "turn/queue", "own3", { createdAt: 30, queueEntryIds: ["q_own3"] })],
  });
  expect(arriving.map((row) => row.id)).toEqual(["foreign2", "own2", "own3"]);
});

// A steer the session accepted as its Nth input. The ids below sort against
// that order.
function acceptedSteer(id: string, sequence: number, overrides: Partial<PendingMutation> = {}): PendingMutation {
  return pending(id, "turn/steer", id, { turnId: `turn_m${sequence}`, ...overrides });
}

test("steers of other clients stand in the session's order", () => {
  const model = threadModel({
    pendingMutations: [acceptedSteer("z", 7), acceptedSteer("a", 9), acceptedSteer("m", 10)],
  });
  expect(project({ model }).map((row) => row.id)).toEqual(["z", "a", "m"]);
});

test("steers that took queue entries stand in the session's order", () => {
  const model = threadModel({
    pendingMutations: [
      acceptedSteer("z", 7, { method: "turn/promoteQueuedAsSteer", queueEntryIds: ["q1"] }),
      acceptedSteer("a", 9, { method: "turn/promoteQueuedAsSteer", queueEntryIds: ["q2"] }),
    ],
  });
  // The first one's message is this client's own, whose copy lends the row its id.
  const optimistic = [accepted("source", "turn/queue", "z", { createdAt: 50, queueEntryIds: ["q1"] })];
  expect(project({ model }).map((row) => row.id)).toEqual(["z", "a"]);
  expect(project({ model, optimistic }).map((row) => row.queueEntryIds)).toEqual([["q1"], ["q2"]]);
});

test("a row's own time does not move it within the session's order", () => {
  // own2 was written before own1 and reached the session after it.
  const model = threadModel({
    pendingMutations: ["z", "own1", "y", "own2", "a"].map((id, index) => acceptedSteer(id, index + 1)),
  });
  const submittedHere = new Map([
    ["own1", 40],
    ["own2", 20],
  ]);
  const outbox = [
    local("unsent", "turn/steer", "unsent", { createdAt: 60, attempted: false }),
    local("before", "turn/steer", "before", { createdAt: 10, state: "blockedUnknown" }),
  ];
  const refused = [recovery("refused", "rejected", "turn/steer", "refused", { createdAt: 50 })];
  const expected = ["z", "before", "own1", "y", "own2", "a", "refused", "unsent"];
  for (const local of [outbox, [...outbox].reverse()]) {
    const rows = project({ model, submittedHere, outbox: local, recovery: refused });
    expect(rows.map((row) => row.id)).toEqual(expected);
  }
});

test("a queue at rest does not part steers from the session's order", () => {
  // own1's time puts it ahead of own2, which waits in the queue. The steer
  // accepted before own1 has no time here and goes with it.
  const { queue, pendingMutations } = sharedQueue("foreign", "own2");
  const model = threadModel({
    status: { type: "idle" },
    queue,
    pendingMutations: [acceptedSteer("z", 1), acceptedSteer("own1", 2), acceptedSteer("a", 3), ...pendingMutations],
  });
  const submittedHere = new Map([
    ["own1", 10],
    ["own2", 20],
  ]);
  expect(project({ model, submittedHere }).map((row) => row.id)).toEqual(["foreign", "z", "own1", "own2", "a"]);
});

test("steers a running turn takes stand above the queue, and no other row moves", () => {
  const { queue, pendingMutations } = sharedQueue("foreign", "own2");
  const order = (type: string, steers: PendingMutation[], optimistic: MutationOptimisticRecord[] = []) =>
    project({
      model: threadModel({
        status: { type },
        queue,
        pendingMutations: [
          pending("start", "turn/start", "start", { turnId: "turn_m4" }),
          ...steers,
          ...pendingMutations,
        ],
      }),
      submittedHere: new Map([
        ["start", 5],
        ["own2", 20],
      ]),
      optimistic,
      outbox: [
        local("uncertain", "turn/steer", "uncertain", { createdAt: 10, state: "blockedUnknown" }),
        local("unsent", "turn/steer", "unsent", { createdAt: 60, attempted: false }),
      ],
      recovery: [recovery("refused", "rejected", "turn/steer", "refused", { createdAt: 50 })],
    }).map((row) => row.id);
  const others = ["foreign", "start", "uncertain", "own2", "refused", "unsent"];
  const steers = [acceptedSteer("z", 7), acceptedSteer("a", 9)];
  expect(order("active", [])).toEqual(others);
  expect(order("active", steers)).toEqual(["z", "a", ...others]);
  // The receipt is the session's word too, before its list names the steer.
  const receipt = accepted("own", "turn/steer", "own", { createdAt: 40 });
  expect(order("active", steers, [receipt])).toEqual(["z", "a", "own", ...others]);
  // At rest they wait like the queue, in the order the session accepted them.
  for (const type of ["idle", "systemError", "notLoaded", "awaiting"])
    expect(order(type, steers)).toEqual([...others.slice(0, 4), "z", "a", ...others.slice(4)]);
});

test("a turn of another harness leaves an accepted steer behind the message queued before it", () => {
  const { queue, pendingMutations } = sharedQueue("first", "last");
  const order = (harness: string) =>
    project({
      model: threadModel({
        status: { type: "active" },
        harness,
        queue,
        pendingMutations: [...pendingMutations, acceptedSteer("steer", 2)],
      }),
      submittedHere: new Map([
        ["first", 10],
        ["steer", 20],
        ["last", 30],
      ]),
    }).map((row) => row.id);
  expect(order("evener")).toEqual(["steer", "first", "last"]);
  expect(order("claude")).toEqual(["first", "steer", "last"]);
});

test("a list an older daemon sorted by id leaves this client's messages in the order it wrote them", () => {
  const model = threadModel({
    pendingMutations: [acceptedSteer("a", 9), acceptedSteer("b", 8), acceptedSteer("c", 7)],
  });
  const submittedHere = new Map([
    ["c", 10],
    ["a", 30],
  ]);
  expect(project({ model, submittedHere }).map((row) => row.id)).toEqual(["c", "a", "b"]);
});

test("known submission times order first, unknown times after them", () => {
  const model = threadModel({ pendingMutations: [pending("m3", "turn/steer", "foreign")] });
  const rows = project({
    model,
    outbox: [
      local("m2", "turn/start", "second", { createdAt: 20 }),
      local("m1", "turn/start", "first", { createdAt: 10 }),
    ],
  });
  expect(rows.map((row) => row.id)).toEqual(["m1", "m2", "m3"]);
});

test("a refused promote's still-queued row previews from the recovery staging its next promote must carry", () => {
  // The refusal moved the record out of the outbox into recovery, so the
  // projected row carries no outbox/optimistic table for the promote call to
  // forward, while its preview still resolves through the recovery's staged
  // attachment. The queue still names the entry, so the row keeps its Steer.
  const input: InputItem[] = [
    { type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "1", size: "4" } },
  ];
  const refused = recoveryRecord({
    clientMutationId: "m1",
    targetRef: "ref_a",
    method: "turn/promoteQueuedAsSteer",
    payload: { ref: "ref_a", input, clientMutationId: "m1", expectedEntryId: "q1" },
    optimisticDisplay: { method: "turn/promoteQueuedAsSteer", input },
    recoveryKind: "rejected",
    attachments: [
      { presentationId: "p1", marker: 1, name: "shot.png", mediaType: "image/png", kind: "image", size: 4 },
    ],
  });
  const model = threadModel({ queue: { revision: 2, depth: 1, ids: ["q1"], clientMutationIds: ["m1"] } });

  const rows = project({
    recovery: [refused],
    model,
    resolveAttachmentPreviewUrl: (attachment) => `blob:${attachment.presentationId}`,
  });

  expect(rows).toHaveLength(1);
  expect(rows[0]).toMatchObject({
    id: "m1",
    method: "queue",
    state: "queued",
    images: [{ src: "blob:p1", name: "shot.png", attachmentRefId: "p1" }],
  });
  expect(rows[0]?.outbox).toBeUndefined();
  expect(rows[0]?.optimistic).toBeUndefined();
});

test("a shut-down session's unrun start and queued message both read as held", () => {
  const pendingMutations = [
    pending("m-queue", "turn/queue", "queued", { queueEntryIds: ["q1"] }),
    pending("m-start", "turn/start", "accepted"),
  ];
  const queue = {
    depth: 1,
    revision: 3,
    ids: ["q1"],
    clientMutationIds: ["m-queue"],
    texts: ["queued"],
    preview: ["queued"],
  };
  const states = (type: string) =>
    Object.fromEntries(
      project({ model: threadModel({ status: { type }, queue, pendingMutations }) }).map((row) => [row.id, row.state]),
    );
  expect(states("notLoaded")).toEqual({ "m-queue": "held", "m-start": "held" });
  expect(states("active")).toEqual({ "m-queue": "queued", "m-start": "sending" });
});

test("a start behind a parked message or steer goes with the next turn, after what it waits for", () => {
  const start = pending("start", "turn/start", "from a program", { turnId: "turn_m3" });
  const steer = pending("steer", "turn/steer", "steered", { turnId: "turn_m2" });
  const states = (type: string, over: Parameters<typeof threadModel>[0]) =>
    project({ model: threadModel({ status: { type }, ...over }) }).map((row) => [row.id, row.state]);
  const queue = { depth: 1, revision: 1, ids: ["q1"], clientMutationIds: ["queued"], texts: ["queued"] };
  const queued = pending("queued", "turn/queue", "queued", { queueEntryIds: ["q1"] });

  const waiting = { queue, pendingMutations: [queued, start] };
  expect(states("idle", waiting)).toEqual([
    ["queued", "held"],
    ["start", "held"],
  ]);
  expect(Object.fromEntries(states("active", waiting))).toEqual({ queued: "queued", start: "sending" });
  expect(Object.fromEntries(states("idle", { pendingMutations: [start, steer] }))).toEqual({
    start: "held",
    steer: "steering",
  });
  expect(states("idle", { pendingMutations: [start] })).toEqual([["start", "sending"]]);
});

test("an ended start keeps its place ahead of the queue, on every session status", () => {
  const pendingMutations = [pending("m-start", "turn/start", "words", { executionState: "failureRecording" })];
  const queue = {
    depth: 1,
    revision: 3,
    ids: ["q1"],
    clientMutationIds: ["m-queue"],
    texts: ["queued"],
    preview: ["queued"],
  };
  for (const type of ["notLoaded", "idle", "active"]) {
    const rows = project({ model: threadModel({ status: { type }, queue, pendingMutations }) });
    expect(rows.map((row) => row.id)).toEqual(["m-start", "m-queue"]);
    expect(rows[0]).toMatchObject({ state: "ended" });
  }
});
