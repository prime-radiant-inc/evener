import { expect, test } from "vitest";
import type { InputItem } from "../../types.gen";
import { canEditQueuedMessage, canRemoveQueuedMessage } from "./queuedMessages";
import type { MutationOutboxRecord } from "./records";

function queuedRecord(method: string, overrides: Partial<MutationOutboxRecord> = {}): MutationOutboxRecord {
  const input = [{ type: "text" as const, text: "queued input" }];
  return {
    version: 1,
    clientMutationId: `mutation-${method}`,
    intentSequence: 1,
    createdAt: 1,
    targetRef: "local:thread-1",
    threadId: "thread-1",
    method,
    payload: { ref: "local:thread-1", input },
    attachments: [],
    optimisticDisplay: { method, input },
    state: "submitting",
    attempted: false,
    unresolvedAttempts: 0,
    ...overrides,
  };
}

test("queuedMessageActionsRespectOwnership", () => {
  const canceledQueue = queuedRecord("turn/queue", {
    state: "canceled",
    attempted: undefined,
    unresolvedAttempts: undefined,
  });
  const unattemptedQueue = queuedRecord("turn/queue");
  const attemptedQueue = queuedRecord("turn/queue", {
    attempted: true,
    unresolvedAttempts: 1,
  });
  const contradictoryCanceledQueue = queuedRecord("turn/queue", {
    state: "canceled",
    attempted: false,
    unresolvedAttempts: 1,
  });
  const unknownQueue = queuedRecord("turn/queue", {
    state: "blockedUnknown",
    attempted: true,
    unresolvedAttempts: 1,
  });
  const legacyUnknownQueue = queuedRecord("turn/queue", {
    attempted: undefined,
    unresolvedAttempts: undefined,
  });
  const note = queuedRecord("notes/human/set");
  const stop = queuedRecord("turn/interrupt");
  const unattemptedPromotion = queuedRecord("turn/promoteQueuedAsSteer", {
    payload: { ref: "local:thread-1", expectedEntryId: "queue-1" },
  });
  const emptyDrain = queuedRecord("turn/drainAsSteer", {
    payload: { ref: "local:thread-1", expectedQueueRevision: 3 },
  });
  const contentDrain = queuedRecord("turn/drainAsSteer", {
    payload: {
      ref: "local:thread-1",
      expectedQueueRevision: 3,
      input: [{ type: "command", name: "inspect" }],
    },
  });
  // A staged attachment is composer input even when the draft carries no text:
  // deleting the inline [file N] marker leaves an input list that is the whole
  // message, so the held drain is not the empty drain.
  const drainWith = (item: InputItem): MutationOutboxRecord =>
    queuedRecord("turn/drainAsSteer", {
      payload: { ref: "local:thread-1", expectedQueueRevision: 3, input: [item] },
      optimisticDisplay: { method: "turn/drainAsSteer", input: [item] },
    });
  const fileDrain = drainWith({ type: "file", mediaType: "application/pdf", name: "report.pdf" });
  const imageDrain = drainWith({ type: "image", mediaType: "image/png", name: "shot.png" });

  expect(canEditQueuedMessage(canceledQueue)).toBe(true);
  expect(canRemoveQueuedMessage(canceledQueue)).toBe(true);
  expect(canEditQueuedMessage(unattemptedQueue)).toBe(true);
  // Another pass is sending the submitting row: the click must not race it.
  expect(canEditQueuedMessage(attemptedQueue)).toBe(false);
  expect(canRemoveQueuedMessage(attemptedQueue)).toBe(false);
  // A canceled row is parked, and an uncertain row closes its queue: both are
  // the user's to clear, whatever their attempt evidence says.
  expect(canEditQueuedMessage(contradictoryCanceledQueue)).toBe(true);
  expect(canRemoveQueuedMessage(contradictoryCanceledQueue)).toBe(true);
  // Uncertain delivery is the user's to clear or to send again as a new message.
  expect(canEditQueuedMessage(unknownQueue)).toBe(true);
  expect(canRemoveQueuedMessage(unknownQueue)).toBe(true);
  expect(canEditQueuedMessage(legacyUnknownQueue)).toBe(false);
  expect(canEditQueuedMessage(note)).toBe(false);
  expect(canRemoveQueuedMessage(note)).toBe(false);
  expect(canEditQueuedMessage(stop)).toBe(false);
  expect(canRemoveQueuedMessage(stop)).toBe(false);
  expect(canEditQueuedMessage(unattemptedPromotion)).toBe(false);
  expect(canRemoveQueuedMessage(unattemptedPromotion)).toBe(true);
  expect(canEditQueuedMessage(emptyDrain)).toBe(false);
  expect(canRemoveQueuedMessage(emptyDrain)).toBe(true);
  expect(canEditQueuedMessage(contentDrain)).toBe(true);
  expect(canRemoveQueuedMessage(contentDrain)).toBe(true);
  expect(canEditQueuedMessage(fileDrain)).toBe(true);
  expect(canRemoveQueuedMessage(fileDrain)).toBe(true);
  expect(canEditQueuedMessage(imageDrain)).toBe(true);
  expect(canRemoveQueuedMessage(imageDrain)).toBe(true);
});

test.each(["turn/start", "turn/steer"])("allows unattempted and canceled %s compositions", (method) => {
  for (const state of ["submitting", "canceled"] as const) {
    const record = queuedRecord(method, { state });
    expect(canEditQueuedMessage(record)).toBe(true);
    expect(canRemoveQueuedMessage(record)).toBe(true);
  }
});

// RoboRev round-2 H2, REWRITTEN for Jesse's 2026-11-03 ruling on the #5583
// collision: both Edit and Remove reach an inherited-wire row like any local
// message - hiding the verb was the old fix, and the ruling supersedes it.
// The duplicate problem that gate closed is solved MECHANICALLY instead: the
// edit seam stamps the row's delivery-uncertainty identity onto the editing
// recovery (the same marking transferToRecovery does), so an UNCHANGED
// resend replays under the inherited wire id and the daemon's journal
// dedupes it, while changed content resends as the user's new message under
// a fresh id. Those contracts are pinned at the storage seam
// (mutationOutboxIndexedDB.queuedMessages.test.ts).
test("an inherited-wire replacement is editable and removable like any local row (Jesse's 2026-11-03 ruling)", () => {
  const input = [{ type: "text" as const, text: "queued input" }];
  const inheritedReplacement = queuedRecord("turn/start", {
    state: "canceled",
    clientMutationId: "mutation-fresh",
    payload: { ref: "local:thread-1", clientMutationId: "mutation-inherited", input },
  });
  expect(canEditQueuedMessage(inheritedReplacement)).toBe(true);
  expect(canRemoveQueuedMessage(inheritedReplacement)).toBe(true);
  // The no-op pin: a row whose payload id is its own key keeps its
  // eligibility - this is every row native ever writes.
  const ordinaryRow = queuedRecord("turn/start", {
    state: "canceled",
    clientMutationId: "mutation-own",
    payload: { ref: "local:thread-1", clientMutationId: "mutation-own", input },
  });
  expect(canEditQueuedMessage(ordinaryRow)).toBe(true);
  expect(canRemoveQueuedMessage(ordinaryRow)).toBe(true);
});

// A staged attachment is composer input even when the draft carries no text:
// deleting the inline [file N] marker leaves an input list that is the whole
// message, so the held drain is not the empty drain.
const drainWith = (item: InputItem): MutationOutboxRecord =>
  queuedRecord("turn/drainAsSteer", {
    payload: { ref: "local:thread-1", expectedQueueRevision: 3, input: [item] },
    optimisticDisplay: { method: "turn/drainAsSteer", input: [item] },
  });

// Ownership matrix: a canceled row is parked and an uncertain row closes its
// queue, so both are the user's to clear or resend; an attempted submitting
// row is being sent by another pass, so neither edit nor remove may race it.
type QueuedMessageActionCase = [name: string, record: MutationOutboxRecord, edit: boolean, remove?: boolean];

const queuedMessageActionCases: QueuedMessageActionCase[] = [
  [
    "a canceled queue row is editable and removable",
    queuedRecord("turn/queue", { state: "canceled", attempted: undefined, unresolvedAttempts: undefined }),
    true,
    true,
  ],
  ["an unattempted queue row is editable", queuedRecord("turn/queue"), true],
  [
    "an attempted queue row is neither editable nor removable",
    queuedRecord("turn/queue", { attempted: true, unresolvedAttempts: 1 }),
    false,
    false,
  ],
  [
    "a canceled queue row with indeterminate attempts is editable and removable",
    queuedRecord("turn/queue", { state: "canceled", attempted: false, unresolvedAttempts: 1 }),
    true,
    true,
  ],
  [
    "a blockedUnknown queue row is editable and removable",
    queuedRecord("turn/queue", { state: "blockedUnknown", attempted: true, unresolvedAttempts: 1 }),
    true,
    true,
  ],
  [
    "a submitting queue row with unknown attempts is not editable",
    queuedRecord("turn/queue", { attempted: undefined, unresolvedAttempts: undefined }),
    false,
  ],
  ["a notes row is neither editable nor removable", queuedRecord("notes/human/set"), false, false],
  ["an interrupt row is neither editable nor removable", queuedRecord("turn/interrupt"), false, false],
  [
    "an unattempted promote row is removable but not editable",
    queuedRecord("turn/promoteQueuedAsSteer", {
      payload: { ref: "local:thread-1", expectedEntryId: "queue-1" },
    }),
    false,
    true,
  ],
  [
    "an empty drain row is removable but not editable",
    queuedRecord("turn/drainAsSteer", {
      payload: { ref: "local:thread-1", expectedQueueRevision: 3 },
    }),
    false,
    true,
  ],
  [
    "a drain row with command content is editable and removable",
    queuedRecord("turn/drainAsSteer", {
      payload: {
        ref: "local:thread-1",
        expectedQueueRevision: 3,
        input: [{ type: "command", name: "inspect" }],
      },
    }),
    true,
    true,
  ],
  [
    "a drain row with a staged file is editable and removable",
    drainWith({ type: "file", mediaType: "application/pdf", name: "report.pdf" }),
    true,
    true,
  ],
  [
    "a drain row with a staged image is editable and removable",
    drainWith({ type: "image", mediaType: "image/png", name: "shot.png" }),
    true,
    true,
  ],
];

test.each<QueuedMessageActionCase>(queuedMessageActionCases)("%s", (_name, record, edit, remove) => {
  expect(canEditQueuedMessage(record)).toBe(edit);
  if (remove !== undefined) {
    expect(canRemoveQueuedMessage(record)).toBe(remove);
  }
});
