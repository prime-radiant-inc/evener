// @vitest-environment node

import { loneSurrogateUnits } from "@evener/appwire-client/testing/loneSurrogates";
import { expect, test } from "vitest";
import type { ThreadModel } from "../../model";
import { applyNotification } from "../../reducer";
import { BROWSER_SEND_QUEUE_POLICY, sendQueueGate } from "../../sendQueueGate";
import { SHUT_DOWN_STATUSES } from "../../submitRouting";
import { withHeldWaitingInput } from "../../transcriptHistory";
import type { InputItem, PendingMutation, QueueState } from "../../types.gen";
import type { PendingTurnEntry } from "./pendingEntries";
import {
  filePlaceholder,
  imagePlaceholder,
  normalizeText,
  outboxRecordPreview,
  ownPendingSend,
  ownPendingTurnInput,
  parseImagePlaceholder,
  pendingEntryPreview,
  queueEntryAt,
  queueEntryPreviewText,
  reconcilePendingEntries,
  truncateForDisplay,
} from "./pendingEntries";
import type { MutationOutboxRecord } from "./records";
import { threadModel as model } from "./testing";

test("normalizeText collapses whitespace and trims", () => {
  expect(normalizeText("fix   the\n\nlint   errors")).toBe("fix the lint errors");
  expect(normalizeText("  hello world  ")).toBe("hello world");
  expect(normalizeText("   \n\t  ")).toBe("");
});

test("imagePlaceholder names the image count", () => {
  expect(imagePlaceholder(0)).toBe("");
  expect(imagePlaceholder(1)).toBe("[image]");
  expect(imagePlaceholder(2)).toBe("[2 images]");
  expect(imagePlaceholder(8)).toBe("[8 images]");
});

test("filePlaceholder names the file count", () => {
  expect(filePlaceholder(0)).toBe("");
  expect(filePlaceholder(1)).toBe("[file]");
  expect(filePlaceholder(2)).toBe("[2 files]");
  expect(filePlaceholder(9)).toBe("[9 files]");
});

test("pendingEntryPreview falls back to a file placeholder only when text is empty", () => {
  const base = { text: "", imageCount: 0, skillNames: [] as string[], commandNames: [] as string[] };
  expect(pendingEntryPreview({ ...base, fileCount: 1 })).toBe("[file]");
  expect(pendingEntryPreview({ ...base, fileCount: 2 })).toBe("[2 files]");
  // The daemon's own preview prefers the image placeholder when a row carries
  // both kinds (agent/session_queue.go's queuedEntryPreviewLine), so the
  // projection keeps that one grammar instead of inventing a second.
  expect(pendingEntryPreview({ ...base, imageCount: 1, fileCount: 2 })).toBe("[image]");
  expect(pendingEntryPreview({ ...base, text: "look", fileCount: 2 })).toBe("look");
  expect(pendingEntryPreview({ ...base, fileCount: 0 })).toBe("");
});

test("queueEntryAt reads the wire's FIFO-aligned file counts, defaulting to zero", () => {
  expect(queueEntryAt({ preview: ["a", "b"], fileCounts: [2] }, 0).fileCount).toBe(2);
  expect(queueEntryAt({ preview: ["a", "b"], fileCounts: [2] }, 1).fileCount).toBe(0);
  expect(queueEntryAt({ preview: ["a"] }, 0).fileCount).toBe(0);
});

test("parseImagePlaceholder reads the same grammar", () => {
  expect(parseImagePlaceholder(undefined)).toBe(0);
  expect(parseImagePlaceholder("hello")).toBe(0);
  expect(parseImagePlaceholder("[image]")).toBe(1);
  expect(parseImagePlaceholder(" [2 images] ")).toBe(2);
});

test("queueEntryPreviewText prefers normalized text and falls back to images", () => {
  expect(queueEntryPreviewText("  Fix the lint errors  ", 3)).toBe("Fix the lint errors");
  expect(queueEntryPreviewText("", 1)).toBe("[image]");
  expect(queueEntryPreviewText("   ", 2)).toBe("[2 images]");
  expect(queueEntryPreviewText("", 0)).toBe("");
});

test("truncateForDisplay returns text unchanged at or under the 140-char default cap", () => {
  expect(truncateForDisplay("a".repeat(140))).toBe("a".repeat(140));
  expect(truncateForDisplay("short text")).toBe("short text");
});

test("truncateForDisplay caps text over 140 chars to 140 chars plus a trailing ellipsis", () => {
  expect(truncateForDisplay("a".repeat(141))).toBe(`${"a".repeat(140)}…`);
});

test("truncateForDisplay accepts a custom max length", () => {
  expect(truncateForDisplay("abcdef", 4)).toBe("abcd…");
  expect(truncateForDisplay("abcd", 4)).toBe("abcd");
});

test("truncateForDisplay drops a surrogate pair whole when the cut would split it", () => {
  // U+1F600 (😀) is D83D DE00, and the default cap's 140th unit is the pair's
  // high half: slicing at 140 alone would end on D83D before the ellipsis.
  const truncated = truncateForDisplay(`${"a".repeat(139)}😀`);
  expect(loneSurrogateUnits(truncated)).toEqual([]);
  // The retreat leaves 139 units before the ellipsis, so the last kept unit is
  // the plain 'a', not D83D.
  const body = truncated.slice(0, -1);
  expect(body).toHaveLength(139);
  expect(body.charCodeAt(body.length - 1)).toBe(0x61);
});

test("truncateForDisplay keeps a pair that ends exactly at the cap whole", () => {
  // U+20000 is D840 DC00: a non-BMP character whose pair ends exactly at the
  // 140th unit, so the cut needs no retreat and nothing is orphaned.
  const pair = String.fromCodePoint(0x20000);
  const truncated = truncateForDisplay(`${"a".repeat(138)}${pair}b`);
  expect(loneSurrogateUnits(truncated)).toEqual([]);
  const body = truncated.slice(0, -1);
  expect(body).toHaveLength(140);
  expect(body.codePointAt(body.length - 2)).toBe(0x20000);
});

test("pendingEntryPreview preserves the entry's own line structure", () => {
  const entry = {
    text: "step 1:\n    do the thing\n\nstep 2:\n    do the next thing",
    imageCount: 0,
    skillNames: ["fixer"],
    commandNames: [] as string[],
  };
  expect(pendingEntryPreview(entry)).toBe("step 1:\n    do the thing\n\nstep 2:\n    do the next thing [skill: fixer]");
  // A blank text still composes to the image placeholder.
  expect(pendingEntryPreview({ ...entry, text: "   ", skillNames: [] })).toBe("");
});
function outbox(
  clientMutationId: string,
  method = "turn/start",
  text = "hello",
  state: MutationOutboxRecord["state"] = "submitting",
): MutationOutboxRecord {
  const input = [{ type: "text", text }];
  return {
    version: 1,
    clientMutationId,
    intentSequence: Number(clientMutationId.replace(/\D/g, "")) || 1,
    createdAt: 1,
    state,
    targetRef: "ref_a",
    threadId: "thread_a",
    method,
    payload: { ref: "ref_a", input, clientMutationId },
    attachments: [],
    optimisticDisplay: { method, input },
  };
}

// The ids this client's own durable projection has held. Empty unless a test
// is specifically about a submission whose local record is already gone.
const NOTHING_SUBMITTED_HERE: ReadonlyMap<string, number> = new Map();

// The safe unattributed-only answer a caller with no ClientIdentity instance
// handy still gets. Every outbox() fixture below leaves originClientId unset,
// so this is indistinguishable from a real identity's rule for them; the
// "names this client" branch gets its own predicate and test further down.
const UNATTRIBUTED_ONLY = (record: { originClientId?: string }): boolean => record.originClientId === undefined;

// A retargeted resend targets the destination a peer chose while the pane
// that authored it stays its displayedRef (records.ts' field contract). The
// blocked, canceled and recovery selectors already match displayedRef for
// exactly that reason; the entries reconcile is the one remaining surface,
// and without the same widening an in-flight resend (attempted, submitting)
// vanishes from its author's pane for the whole send: the editable selector
// drops it (attempted), and the reconcile drops it too (targetRef is the
// destination). The author keeps seeing their undelivered work.
test("a retargeted in-flight resend stays in its author's pending entries", () => {
  const retargeted: MutationOutboxRecord = {
    ...outbox("mutation_retargeted"),
    targetRef: "local:resumed",
    displayedRef: "ref_a",
    attempted: true,
  };
  expect(reconcilePendingEntries("ref_a", [retargeted], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY)).toEqual([
    // The entry keeps its own destination as its ref: presentation follows
    // the displayed pane, routing keeps the record's targetRef.
    expect.objectContaining({ id: "mutation_retargeted", ref: "local:resumed", method: "send" }),
  ]);
});

test("two same-text outbox records remain distinct by client mutation identity", () => {
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1"), outbox("mutation_2")],
      model(),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toMatchObject([
    { id: "mutation_1", text: "hello", source: "outbox" },
    { id: "mutation_2", text: "hello", source: "outbox" },
  ]);
});

// A queued submission can carry ONLY skills, with no typed prose. The
// canonical skill name is then the entry's entire content, so the pending
// projection has to keep it - otherwise the row on screen is blank until the
// daemon's own queue record arrives. Collection goes through the project's one
// canonicalizer: a padded or duplicated raw item collapses to the same name.
test("a skill-only pending entry carries its canonical skill selection", () => {
  const skillInput: InputItem[] = [
    { type: "skill", name: " pkg:probe " },
    { type: "skill", name: "pkg:probe" },
  ];
  const record: MutationOutboxRecord = {
    ...outbox("mutation_1", "turn/queue", ""),
    payload: { ref: "ref_a", input: skillInput, clientMutationId: "mutation_1" },
    optimisticDisplay: { method: "turn/queue", input: skillInput },
  };
  expect(reconcilePendingEntries("ref_a", [record], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY)).toEqual([
    expect.objectContaining({ id: "mutation_1", text: "", imageCount: 0, skillNames: ["pkg:probe"] }),
  ]);
});

test("pending input retains a command alongside the same-spelling skill across serialized recovery", () => {
  const input: InputItem[] = [
    { type: "skill", name: "probe" },
    { type: "command", name: "probe" },
    { type: "command", name: "probe" },
  ];
  const record: MutationOutboxRecord = {
    ...outbox("mutation_1", "turn/queue", ""),
    payload: { ref: "ref_a", input, clientMutationId: "mutation_1" },
    optimisticDisplay: { method: "turn/queue", input },
  };
  const recovered = JSON.parse(JSON.stringify(record)) as MutationOutboxRecord;
  expect(
    reconcilePendingEntries("ref_a", [recovered], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY),
  ).toMatchObject([{ skillNames: ["probe"], commandNames: ["probe"] }]);
});

// RoboRev round-1 M3: a mint's replacement carries the ORIGINAL wire id in
// its payload while owning a fresh storage key, so the durable record and
// the daemon's feed name the same composition under two ids. The pending
// projection is keyed by the effective wire identity, or the one composition
// projects twice - and a reflected feed id must retire the durable
// replacement that carries it.
function mintedReplacement(): MutationOutboxRecord {
  const record = outbox("mutation_20");
  return {
    ...record,
    payload: { ...record.payload, clientMutationId: "mutation_1" },
  };
}

test("a replacement row and its feed identity project as one pending entry", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/steer",
    input: [{ type: "text", text: "hello" }],
    executionState: "claimed",
    projectionState: "reflected",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [mintedReplacement()],
      model({ pendingMutations: [pending] }),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toHaveLength(1);
});

test("a reflected wire identity retires the replacement's pending entry", () => {
  const reflected = model();
  reflected.queue = { revision: 1, clientMutationIds: ["mutation_1"] };
  expect(
    reconcilePendingEntries("ref_a", [mintedReplacement()], reflected, NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY),
  ).toEqual([]);
});

test("the authoritative pending projection replaces the same outbox identity", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/steer",
    input: [{ type: "text", text: "keep steering" }],
    executionState: "claimed",
    projectionState: "reflected",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1", "turn/steer", "keep steering")],
      model({ pendingMutations: [pending] }),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([
    expect.objectContaining({
      id: "mutation_1",
      method: "steer",
      state: "claimed",
      source: "authoritative",
    }),
  ]);
});

// `source` says which projection is DESCRIBING the row and flips to
// "authoritative" the moment a hydrate reports the same clientMutationId.
// Whose submission it is cannot flip with it - the id is the same submission
// either way - and that is the question send/queue routing asks (tier 6 of
// deriveSendQueueAvailability takes strictly this client's own sends).
test("a locally submitted mutation stays this client's own once the authoritative projection describes it", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/start",
    input: [{ type: "text", text: "hello" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1")],
      model({ pendingMutations: [pending] }),
      new Map(),
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([expect.objectContaining({ id: "mutation_1", source: "authoritative", fromThisClient: true })]);
});

// The hydrate that re-describes the row also settles the durable record behind
// it (the host's reconcileIdentities -> settleApplied), so the outbox list is
// empty by the time the next message is composed. The submitted-here identities
// are what carries the answer across that deletion.
test("a mutation this client submitted stays its own after its durable record is settled away", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/start",
    input: [{ type: "text", text: "hello" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [],
      model({ pendingMutations: [pending] }),
      new Map([["mutation_1", 1]]),
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([expect.objectContaining({ id: "mutation_1", source: "authoritative", fromThisClient: true })]);
});

test("a pending mutation this client never submitted is not its own", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_from_another_client",
    method: "turn/start",
    input: [{ type: "text", text: "someone else's message" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [],
      model({ pendingMutations: [pending] }),
      new Map([["mutation_1", 1]]),
      UNATTRIBUTED_ONLY,
    ),
    // createdAt: undefined pins no-inheritance from the
    // authoritative side: the foreign id lands in the unknown-createdAt
    // bucket even beside a populated submittedHere map - nothing lets
    // mutation_1's timestamp leak into another client's entry.
  ).toEqual([
    expect.objectContaining({ id: "mutation_from_another_client", fromThisClient: false, createdAt: undefined }),
  ]);
});

test("a foreign durable timestamp survives authoritative replacement", () => {
  const record: MutationOutboxRecord = {
    ...outbox("mutation_1", "turn/steer"),
    createdAt: 1234,
    originClientId: "another-client",
  };
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/steer",
    input: [{ type: "text", text: "hello" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [record],
      model({ pendingMutations: [pending] }),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([expect.objectContaining({ id: "mutation_1", createdAt: 1234, fromThisClient: false })]);
});

test("a transcript item with the identity removes the optimistic projection regardless of text", () => {
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1")],
      model({
        turns: [
          {
            id: "turn_1",
            status: "inProgress",
            items: [
              {
                id: "item_1",
                turnId: "turn_1",
                type: "userMessage",
                text: "server normalized text",
                clientMutationId: "mutation_1",
              },
            ],
          },
        ],
      }),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([]);
});

test("an authoritative queue identity is rendered once rather than duplicated as pending", () => {
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1", "turn/queue")],
      model({ queue: { revision: 1, clientMutationIds: ["mutation_1"] } }),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([]);
});

test("blockedUnknown remains visible and is not converted by elapsed time", () => {
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1", "turn/start", "uncertain", "blockedUnknown")],
      model(),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([
    expect.objectContaining({
      id: "mutation_1",
      state: "blockedUnknown",
      text: "uncertain",
    }),
  ]);
});

// A real ClientIdentity's isOwnMutationRecord answers true for BOTH an
// unattributed record and one whose originClientId names this client
// (records.ts:158-160) - the branch UNATTRIBUTED_ONLY above never exercises.
// An outbox record attributed to this client's own id must reach the entry
// as fromThisClient: true, same as an unattributed one; a record attributed
// to a different id must not.
test("an outbox record whose originClientId names this client is its own", () => {
  const ownedByThisClient = (record: { originClientId?: string }): boolean =>
    record.originClientId === undefined || record.originClientId === "this-client";
  const ownRecord: MutationOutboxRecord = { ...outbox("mutation_1"), originClientId: "this-client" };
  const otherRecord: MutationOutboxRecord = { ...outbox("mutation_2"), originClientId: "another-client" };
  expect(
    reconcilePendingEntries("ref_a", [ownRecord, otherRecord], model(), NOTHING_SUBMITTED_HERE, ownedByThisClient),
  ).toEqual([
    expect.objectContaining({ id: "mutation_1", fromThisClient: true }),
    expect.objectContaining({ id: "mutation_2", fromThisClient: false }),
  ]);
});

test("promote maps to its own PendingMethod, not folded into steer", () => {
  expect(
    reconcilePendingEntries(
      "ref_a",
      [outbox("mutation_1", "turn/promoteQueuedAsSteer", "hello")],
      model(),
      NOTHING_SUBMITTED_HERE,
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([expect.objectContaining({ id: "mutation_1", method: "promote", text: "hello" })]);
});

test("a promote's display input previews in the entry", () => {
  const record: MutationOutboxRecord = {
    ...outbox("mutation_1", "turn/promoteQueuedAsSteer", ""),
    optimisticDisplay: { method: "turn/promoteQueuedAsSteer", input: [{ type: "text", text: "promoted body" }] },
  };
  expect(reconcilePendingEntries("ref_a", [record], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY)).toEqual([
    expect.objectContaining({ id: "mutation_1", method: "promote", text: "promoted body" }),
  ]);
});

test("an active promotion names its expected entry, while a canceled one names only confirmed lineage", () => {
  const activeBase = outbox("mutation_1", "turn/promoteQueuedAsSteer", "");
  const active: MutationOutboxRecord = {
    ...activeBase,
    payload: { ...activeBase.payload, expectedEntryId: "queue_3" },
  };
  const canceledBase = outbox("mutation_2", "turn/promoteQueuedAsSteer", "", "canceled");
  const canceled: MutationOutboxRecord = {
    ...canceledBase,
    payload: { ...canceledBase.payload, expectedEntryId: "queue_4" },
  };
  const confirmed: MutationOutboxRecord = {
    ...outbox("mutation_3", "turn/promoteQueuedAsSteer", "", "canceled"),
    queueEntryIds: ["queue_5"],
  };
  const entries = reconcilePendingEntries(
    "ref_a",
    [active, canceled, confirmed],
    model(),
    NOTHING_SUBMITTED_HERE,
    UNATTRIBUTED_ONLY,
  );
  expect(entries.map((entry) => [entry.id, entry.queueEntryId])).toEqual([
    ["mutation_1", "queue_3"],
    ["mutation_2", undefined],
    ["mutation_3", "queue_5"],
  ]);
});

test("a drain names the queue revision it steers with", () => {
  const drain = outbox("mutation_1", "turn/drainAsSteer", "");
  const record: MutationOutboxRecord = { ...drain, payload: { ...drain.payload, expectedQueueRevision: 7 } };
  const [entry] = reconcilePendingEntries("ref_a", [record], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY);
  expect(entry?.queueRevision).toBe(7);
});

test("an outbox record's file items give its pending entry a file count", () => {
  const input: InputItem[] = [
    { type: "text", text: "send this" },
    { type: "file", name: "report.pdf", mediaType: "application/pdf", metadata: { marker: "1", size: "2048" } },
  ];
  const record: MutationOutboxRecord = {
    ...outbox("mutation_1", "turn/queue", ""),
    payload: { ref: "ref_a", input, clientMutationId: "mutation_1" },
    optimisticDisplay: { method: "turn/queue", input },
  };
  expect(reconcilePendingEntries("ref_a", [record], model(), NOTHING_SUBMITTED_HERE, UNATTRIBUTED_ONLY)).toEqual([
    expect.objectContaining({ id: "mutation_1", text: "send this", imageCount: 0, fileCount: 1 }),
  ]);
  expect(outboxRecordPreview(record)).toMatchObject({ text: "send this", imageCount: 0, fileCount: 1 });
});

test("a carried consumed queue row keeps its file count", () => {
  const [entry] = reconcilePendingEntries(
    "ref_a",
    [],
    model({ queue: { revision: 1, depth: 0, ids: [] } }),
    NOTHING_SUBMITTED_HERE,
    UNATTRIBUTED_ONLY,
    [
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
  );
  expect(entry).toMatchObject({ id: "q1", fileCount: 2 });
});

test("sorts known-createdAt entries first, ascending, with unknown-createdAt after them", () => {
  const late = { ...outbox("mutation_30", "turn/steer", "late"), createdAt: 30 };
  const early = { ...outbox("mutation_10", "turn/steer", "early"), createdAt: 10 };
  const mid = { ...outbox("mutation_20", "turn/steer", "mid"), createdAt: 20 };
  const unknown: PendingMutation = {
    clientMutationId: "mutation_remote",
    method: "turn/steer",
    input: [{ type: "text", text: "remote client's steer" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  const entries = reconcilePendingEntries(
    "ref_a",
    [late, early, mid],
    model({ pendingMutations: [unknown] }),
    NOTHING_SUBMITTED_HERE,
    UNATTRIBUTED_ONLY,
  );
  expect(entries.map((entry) => entry.id)).toEqual(["mutation_10", "mutation_20", "mutation_30", "mutation_remote"]);
});

test("entries the session holds stand in its order, whatever time this client knows for them", () => {
  const steer = (id: string, sequence: number): PendingMutation => ({
    clientMutationId: id,
    method: "turn/steer",
    input: [{ type: "text", text: id }],
    executionState: "accepted",
    projectionState: "pending",
    turnId: `turn_m${sequence}`,
  });
  const order = (pendingMutations: PendingMutation[]) =>
    reconcilePendingEntries(
      "ref_a",
      [{ ...outbox("unsent", "turn/steer", "unsent"), createdAt: 30 }],
      model({ pendingMutations }),
      new Map([["own", 20]]),
      UNATTRIBUTED_ONLY,
    ).map((entry) => entry.id);
  expect(order([steer("z", 7), steer("own", 9), steer("a", 10)])).toEqual(["z", "own", "a", "unsent"]);
  // Sorted by id against the turns the session reserved, the list says nothing.
  expect(order([steer("a", 10), steer("own", 9), steer("z", 7)])).toEqual(["own", "unsent", "a", "z"]);
});

test("the map carrier hands an authoritative entry its createdAt after the settle removed the record", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/steer",
    input: [{ type: "text", text: "hello" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  expect(
    reconcilePendingEntries(
      "ref_a",
      [],
      model({ pendingMutations: [pending] }),
      new Map([["mutation_1", 42]]),
      UNATTRIBUTED_ONLY,
    ),
  ).toEqual([expect.objectContaining({ id: "mutation_1", createdAt: 42, fromThisClient: true })]);
});

// A saved read reports the input a stopped session accepted and never ran.
// Nothing carries it anywhere until the session resumes, which a status that
// still has a daemon never means.
test("input a shut-down session accepted is held until it resumes", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/start",
    input: [{ type: "text", text: "hello" }],
    executionState: "accepted",
    projectionState: "pending",
  };
  const read = (type: string) =>
    reconcilePendingEntries(
      "ref_a",
      [],
      model({ status: { type }, pendingMutations: [pending] }),
      new Map([["mutation_1", 42]]),
      UNATTRIBUTED_ONLY,
    );
  for (const type of SHUT_DOWN_STATUSES) {
    expect(read(type)).toMatchObject([{ id: "mutation_1", state: "held" }]);
    expect(ownPendingSend(read(type))).toBe("held");
    // Retrying it would run it twice.
    expect(ownPendingTurnInput(read(type))).toBe(true);
  }
  expect(read("active")).toMatchObject([{ id: "mutation_1", state: "accepted" }]);
  expect(ownPendingSend(read("active"))).toBe("sending");
});

const QUEUED: QueueState = {
  depth: 1,
  revision: 1,
  ids: ["queue_1"],
  clientMutationIds: ["queued"],
  texts: ["queued"],
};
const waits = (id: string, method: string, place: number, over: Partial<PendingMutation> = {}): PendingMutation => ({
  clientMutationId: id,
  method,
  turnId: `turn_m${place}`,
  executionState: "accepted",
  projectionState: "pending",
  ...over,
});
// A queued message names its entry and no turn.
const QUEUED_MUTATION = waits("queued", "turn/queue", 0, { turnId: undefined, queueEntryIds: ["queue_1"] });
const START = waits("start", "turn/start", 3);
const read = (shown: ThreadModel) =>
  reconcilePendingEntries("ref_a", [], shown, new Map([["start", 42]]), UNATTRIBUTED_ONLY);
const startOf = (shown: ThreadModel) => read(shown).find((entry) => entry.id === "start");

test("a start behind something parked is held, and the next Send runs ahead of it", () => {
  const steers = ["turn/steer", "turn/drainAsSteer", "turn/promoteQueuedAsSteer"];
  const parked = [
    { queue: QUEUED, pendingMutations: [QUEUED_MUTATION, START] },
    ...steers.map((method) => ({ queue: null, pendingMutations: [START, waits("a steer", method, 2)] })),
  ];
  for (const waiting of parked) {
    for (const type of ["idle", "systemError"]) {
      const shown = model({ status: { type }, ...waiting });
      expect(startOf(shown)?.state).toBe("held");
      const pendingSend = ownPendingSend(read(shown));
      expect(pendingSend).toBe("none");
      const gate = { statusType: type, capabilities: { send: true, queue: true }, pendingSend, connected: true };
      expect(sendQueueGate({ ...gate, recovery: { kind: "none" }, policy: BROWSER_SEND_QUEUE_POLICY }).action).toBe(
        "send",
      );
    }
    const running = model({ status: { type: "active" }, ...waiting });
    expect(startOf(running)?.state).toBe("accepted");
    expect(ownPendingSend(read(running))).toBe("sending");
  }
});

test("a start with nothing parked ahead of it is on its way", () => {
  const cases: Partial<ThreadModel>[] = [
    { pendingMutations: [START] },
    // The steer came later, and one of an older daemon does not say when.
    { pendingMutations: [START, waits("a steer", "turn/steer", 4)] },
    { pendingMutations: [START, waits("a steer", "turn/steer", 0, { turnId: undefined })] },
    { pendingMutations: [START, waits("a steer", "turn/steer", 2, { executionState: "claimed" })] },
    // The queue behind a question runs by itself.
    { status: { type: "awaiting" }, queue: QUEUED, pendingMutations: [QUEUED_MUTATION, START] },
  ];
  for (const over of cases) {
    const shown = model({ status: { type: "idle" }, ...over });
    expect(startOf(shown)?.state).toBe("accepted");
    expect(ownPendingSend(read(shown))).toBe("sending");
  }
  const claimed = { ...START, executionState: "claimed" };
  const taken = model({ status: { type: "idle" }, queue: QUEUED, pendingMutations: [QUEUED_MUTATION, claimed] });
  expect(startOf(taken)?.state).toBe("claimed");
});

test("the frames tell a start that begins at once from one that a Stop left behind the queue", () => {
  const target = { threadId: "thr_a", ref: "ref_a" };
  const lists = (shown: ThreadModel, ...pendingMutations: PendingMutation[]) =>
    applyNotification(
      shown,
      { method: "thread/pending-mutations/changed", params: { ...target, pendingMutations } },
      0,
    );
  const turns = (shown: ThreadModel, type: string) =>
    applyNotification(shown, { method: "thread/status/changed", params: { ...target, status: { type } } }, 0);
  const at = (type: string, over: Partial<ThreadModel> = {}) => model({ ...target, status: { type }, ...over });
  const withQueue = { queue: QUEUED, pendingMutations: [QUEUED_MUTATION] };

  // Accepted at rest: it released the hold and runs first.
  const fresh = lists(at("idle", withQueue), QUEUED_MUTATION, START);
  expect(startOf(fresh)?.state).toBe("accepted");
  expect(startOf(lists(fresh, QUEUED_MUTATION, START))?.state).toBe("accepted");

  // A read keeps that while the start waits, and not once a turn took it.
  const second = waits("second", "turn/start", 5);
  const reads = (...pendingMutations: PendingMutation[]) =>
    read(withHeldWaitingInput(at("idle", { queue: QUEUED, pendingMutations }), fresh));
  expect(reads(QUEUED_MUTATION, START).find((entry) => entry.id === "start")?.state).toBe("accepted");
  expect(reads(QUEUED_MUTATION, second).find((entry) => entry.id === "second")?.state).toBe("held");

  // One accepted behind it waits with the queue when a Stop ends its turn.
  const both = lists(fresh, QUEUED_MUTATION, START, second);
  const stopped = turns(lists(turns(both, "active"), QUEUED_MUTATION, second), "idle");
  expect(read(stopped).find((entry) => entry.id === "second")?.state).toBe("held");

  // Accepted during a turn, behind the queue and ahead of it.
  const behind = lists(at("active", withQueue), QUEUED_MUTATION, START);
  expect(startOf(turns(behind, "idle"))?.state).toBe("held");
  const ahead = lists({ ...lists(at("active"), START), queue: QUEUED }, QUEUED_MUTATION, START);
  expect(startOf(turns(ahead, "idle"))?.state).toBe("accepted");
});

// The session still owes it to the conversation. Nothing of it is
// on its way, so the next message neither waits behind it nor queues.
test("a start that ended before the conversation held it is not waiting", () => {
  const pending: PendingMutation = {
    clientMutationId: "mutation_1",
    method: "turn/start",
    input: [{ type: "text", text: "hello" }],
    executionState: "failureRecording",
    projectionState: "pending",
  };
  for (const type of [...SHUT_DOWN_STATUSES, "active", "idle"]) {
    const entries = reconcilePendingEntries(
      "ref_a",
      [],
      model({ status: { type }, pendingMutations: [pending] }),
      new Map([["mutation_1", 42]]),
      UNATTRIBUTED_ONLY,
    );
    expect(entries).toMatchObject([{ id: "mutation_1", state: "ended", text: "hello" }]);
    expect(ownPendingSend(entries)).toBe("none");
    expect(ownPendingTurnInput(entries)).toBe(false);
  }
});

test("ownPendingSend reads a send on its way over one a stopped session holds", () => {
  expect(ownPendingSend([entry({ state: "held" }), entry({ id: "cmid-2" })])).toBe("sending");
});

function entry(over: Partial<PendingTurnEntry> = {}): PendingTurnEntry {
  return {
    id: "cmid-1",
    ref: "ref-1",
    method: "send",
    text: "hello",
    imageCount: 0,
    fileCount: 0,
    skillNames: [],
    state: "submitting",
    source: "outbox",
    fromThisClient: true,
    ...over,
  };
}

test("ownPendingSend counts this client's unreflected send, uncertain ones included", () => {
  expect(ownPendingSend([entry()])).toBe("sending");
  expect(ownPendingSend([entry({ state: "blockedUnknown" })])).toBe("sending");
  expect(ownPendingSend([entry({ state: "accepted", source: "authoritative" })])).toBe("sending");
});

// Any of them opens a turn on a session that reads idle once it goes out, so a
// message behind it would be a second turn/start.
test("ownPendingSend counts whatever still waits in the shared outbox, another tab's included", () => {
  for (const method of ["send", "queue", "steer", "drain", "promote"] as const) {
    for (const fromThisClient of [true, false]) {
      for (const state of ["submitting", "blockedUnknown"] as const) {
        expect(ownPendingSend([entry({ method, state, fromThisClient })])).toBe("sending");
      }
      expect(ownPendingSend([entry({ method, state: "canceled", fromThisClient })])).toBe("none");
    }
  }
  expect(ownPendingSend([entry({ state: "held" }), entry({ id: "cmid-2", method: "queue" })])).toBe("sending");
});

test("ownPendingSend ignores another client's accepted send, and nothing at all", () => {
  expect(ownPendingSend([entry({ state: "accepted", source: "optimistic", fromThisClient: false })])).toBe("none");
  expect(ownPendingSend([])).toBe("none");
  expect(ownPendingSend(null)).toBe("none");
  expect(ownPendingSend(undefined)).toBe("none");
});

test("ownPendingTurnInput counts this client's unsettled sends and queues", () => {
  for (const method of ["send", "queue"] as const) {
    for (const state of ["submitting", "blockedUnknown", "accepted", "claimed"] as const) {
      expect(ownPendingTurnInput([entry({ method, state })])).toBe(true);
    }
  }
});

test("ownPendingTurnInput ignores canceled and other clients' input, and every other method", () => {
  expect(ownPendingTurnInput([entry({ state: "canceled" })])).toBe(false);
  expect(ownPendingTurnInput([entry({ method: "queue", state: "canceled" })])).toBe(false);
  expect(ownPendingTurnInput([entry({ fromThisClient: false })])).toBe(false);
  expect(ownPendingTurnInput([entry({ method: "queue", fromThisClient: false })])).toBe(false);
  for (const method of ["steer", "drain", "promote"] as const) {
    expect(ownPendingTurnInput([entry({ method })])).toBe(false);
  }
  expect(ownPendingTurnInput([])).toBe(false);
  expect(ownPendingTurnInput(null)).toBe(false);
  expect(ownPendingTurnInput(undefined)).toBe(false);
});

test("ownPendingTurnInput sees one own unsettled entry in a mixed list", () => {
  expect(
    ownPendingTurnInput([
      entry({ id: "foreign-send", fromThisClient: false }),
      entry({ id: "own-steer", method: "steer" }),
      entry({ id: "own-canceled", state: "canceled" }),
      entry({ id: "own-queue", method: "queue" }),
    ]),
  ).toBe(true);
  expect(
    ownPendingTurnInput([
      entry({ id: "foreign-send", fromThisClient: false }),
      entry({ id: "own-steer", method: "steer" }),
      entry({ id: "own-canceled", state: "canceled" }),
    ]),
  ).toBe(false);
});

// A Stop can park the queue the session shows, and a plain Send is what runs
// ahead of it, so of the input a read reports only a send counts.
test("of the input the session accepted, ownPendingSend counts this client's sends and unshown queued messages", () => {
  for (const state of ["accepted", "claimed", "held"] as const) {
    const accepted = { state, source: "authoritative" } as const;
    expect(ownPendingSend([entry({ ...accepted, method: "send" })])).toBe(state === "held" ? "held" : "sending");
    expect(ownPendingSend([entry({ ...accepted, method: "queue" })])).toBe("none");
    expect(ownPendingSend([entry({ ...accepted, method: "steer" })])).toBe("none");
    expect(ownPendingSend([entry({ ...accepted, method: "send", fromThisClient: false })])).toBe("none");
  }
  // Until the session shows a queued message, nothing parked it: a message behind
  // it queues. The session has it, so it is not what would resume that session.
  const unshown = { state: "accepted", source: "optimistic" } as const;
  expect(ownPendingSend([entry({ ...unshown, method: "queue" })])).toBe("held");
  expect(ownPendingSend([entry({ ...unshown, method: "queue", fromThisClient: false })])).toBe("none");
  expect(ownPendingSend([entry({ ...unshown, method: "steer" })])).toBe("none");
});
