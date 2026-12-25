// @vitest-environment node
// The shared reducer's versioned history, live overlay and open-turn display
// rule (docs/superpowers/specs/2026-09-25-transcript-read-model-design.md:
// "Recorded length", "Reads", "Live history notifications", "The live
// overlay", "Turn status"). One test per client rule, each on minimal wire
// fixtures.

import { describe, expect, test } from "vitest";
import { displayTurnStatus } from "./itemFailure";
import { type ItemModel, SYSTEM_PRELUDE_TURN_ID, type ThreadModel } from "./model";
import { applyNotification, notificationsPastRead } from "./reducer";
import { parseArgs } from "./toolCallText";
import { currentTranscriptState, decodeCurrentTranscriptState } from "./transcriptCache";
import {
  applyHistoryReadFailure,
  applyReadModel,
  applyReadResponse,
  hydrateThread,
  invalidateHistory,
  issueLatestWindowRead,
  mergeOlderItemPage,
  pruneBackgroundHistoryBodies,
} from "./transcriptHistory";
import { itemTextPresence } from "./transcriptItems";
import type {
  AnyNotification,
  HistoryChanges,
  OverlayItem,
  Thread,
  ThreadCapabilities,
  ThreadItem,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  Turn,
} from "./types.gen";

const REF = "ref_h";
const THREAD_ID = "thr_h";
const NOW = 5000;

const CAPABILITIES: ThreadCapabilities = {
  send: true,
  steer: true,
  interrupt: true,
  compact: true,
  clear: true,
  forkFromTurn: true,
  shutdown: true,
  changeModel: true,
  changeVisionModel: true,
  queue: true,
  goal: true,
  sharedNotes: true,
  rename: true,
};

function thread(turns: Turn[], activeTurnId?: string): Thread {
  return {
    id: THREAD_ID,
    sessionId: "sess_h",
    preview: "",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: activeTurnId ? { type: "active" } : { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    turns,
    evener: {
      ref: REF,
      capabilities: CAPABILITIES,
      queue: { revision: 0 },
      ...(activeTurnId ? { activeTurnId } : {}),
    },
  };
}

function itemKey(turnId: string, ordinal: number, part = 0): string {
  return `apptranscript-item-v2:${turnId}:${ordinal}:${part}`;
}

// A projected history item: identity, position and version all follow from
// the entry ordinal it was projected from.
function item(turnId: string, ordinal: number, overrides: Partial<ThreadItem> = {}): ThreadItem {
  const key = itemKey(turnId, ordinal, overrides.position?.item ?? 0);
  return {
    type: "agentMessage",
    id: key,
    transcriptKey: key,
    turnId,
    position: { entry: ordinal + 1, item: 0 },
    version: ordinal + 1,
    text: `entry ${ordinal}`,
    ...overrides,
  };
}

function turn(id: string, version: number, items: ThreadItem[] = [], status = "completed"): Turn {
  return { id, itemsView: "full", status, version, items };
}

interface Snapshot {
  bootGeneration?: string;
  epoch?: number;
  incarnation?: string;
  length?: number;
}

function read(
  turns: Turn[],
  options: Snapshot & {
    requestGeneration?: number;
    overlay?: OverlayItem[];
    authoritative?: boolean;
    changes?: HistoryChanges;
    olderCursor?: string;
    activeTurnId?: string;
  } = {},
): ThreadReadResponse {
  return {
    thread: thread(turns, options.activeTurnId),
    requestGeneration: options.requestGeneration ?? 1,
    bootGeneration: options.bootGeneration ?? "1",
    epoch: options.epoch ?? 0,
    snapshot: { incarnation: options.incarnation ?? "inc_a", length: options.length ?? 100 },
    overlay: options.overlay ?? [],
    ...(options.authoritative === undefined ? {} : { authoritative: options.authoritative }),
    ...(options.changes ? { changes: options.changes } : {}),
    ...(options.olderCursor ? { olderCursor: options.olderCursor } : {}),
  };
}

test.each([
  { type: "steering", source: "user", steeringKind: undefined },
  { type: "steering", source: undefined, steeringKind: "interrupted" },
  { type: "steering", source: "daemon", steeringKind: undefined },
  { type: "steering", source: "user", steeringKind: "human-note" },
  { type: "steering", source: undefined, steeringKind: undefined },
  { type: "agentMessage", source: "user", steeringKind: "interrupted" },
])("background pruning keeps only steering boundary metadata for $type/$source/$steeringKind", (metadata) => {
  const body = item("turn_boundary", 0, {
    ...metadata,
    text: "BODY_SENTINEL",
    argumentsJson: "ARGUMENT_SENTINEL",
  });
  const model = hydrateThread(read([turn("turn_boundary", 1, [body])]), REF, NOW);
  const pruned = pruneBackgroundHistoryBodies(model);
  const identity = pruned.history?.turns[0]?.items[0];
  if (!identity) throw new Error("Missing canonical identity");
  expect(identity.id).toBe(body.id);
  expect(identity.text).toBe("");
  expect(identity.bodyOmitted).toBe(true);
  expect(itemTextPresence(identity)).toBe("omitted");
  expect(identity.argumentsJSON).toBeUndefined();
  expect(identity.source).toBe(metadata.type === "steering" ? metadata.source : undefined);
  expect(identity.steeringKind).toBe(metadata.type === "steering" ? metadata.steeringKind : undefined);
  // Retaining classification must not turn an identity-only item into a body.
  expect(pruned.turns.flatMap((turn) => turn.items)).toEqual([]);
  const again = pruneBackgroundHistoryBodies(pruned);
  expect(again.history?.turns).toEqual(pruned.history?.turns);
  expect(again.turns.flatMap((turn) => turn.items)).toEqual([]);
});

function page(turns: Turn[], options: Snapshot & { authoritative?: boolean } = {}): ThreadTurnsListResponse {
  return {
    data: turns,
    bootGeneration: options.bootGeneration ?? "1",
    epoch: options.epoch ?? 0,
    snapshot: { incarnation: options.incarnation ?? "inc_a", length: options.length ?? 100 },
    ...(options.authoritative === undefined ? {} : { authoritative: options.authoritative }),
  };
}

function updated(items: ThreadItem[], turns: Turn[] = [], options: Snapshot = {}): AnyNotification {
  return {
    method: "history/updated",
    params: {
      threadId: THREAD_ID,
      ref: REF,
      bootGeneration: options.bootGeneration ?? "1",
      epoch: options.epoch ?? 0,
      snapshot: { incarnation: options.incarnation ?? "inc_a", length: options.length ?? 200 },
      turns: turns.map(({ items: _items, ...rest }) => rest),
      items,
    },
  };
}

function upserted(overlayItem: OverlayItem): AnyNotification {
  return { method: "overlay/upserted", params: { threadId: THREAD_ID, ref: REF, item: overlayItem } };
}

function delta(key: string, text: string, field = "text"): AnyNotification {
  return { method: "overlay/delta", params: { threadId: THREAD_ID, ref: REF, key, field, delta: text } };
}

function streamOverlay(turnId: string, roundId: string, attempt: number, text: string): OverlayItem {
  const streamId = `${roundId}/${attempt}`;
  const key = `stream:${streamId}:agentMessage`;
  return {
    key,
    kind: "stream",
    turnId,
    roundId,
    streamId,
    item: { type: "agentMessage", id: key, turnId, roundId, text, status: "inProgress" },
  };
}

function toolOverlay(turnId: string, roundId: string, historyKey: string, output: string): OverlayItem {
  const key = `tool:${historyKey}`;
  return {
    key,
    kind: "tool",
    turnId,
    roundId,
    callId: "call_1",
    historyKey,
    item: { type: "commandExecution", id: key, turnId, roundId, callId: "call_1", output, status: "inProgress" },
  };
}

function noticeOverlay(n: number, anchorEntry: number, turnId: string): OverlayItem {
  const key = `notice:${n}`;
  return {
    key,
    kind: "notice",
    turnId,
    anchor: { entry: anchorEntry, item: 1 << 30, sub: n },
    item: { type: "systemMessage", id: key, turnId, text: `notice ${n}`, status: "completed" },
  };
}

// What a reader sees: each displayed turn and the ids of its items in order.
function shown(model: ThreadModel): Array<[string, string[]]> {
  return model.turns.map((t) => [t.id, t.items.map((i) => i.id)]);
}

function textOf(model: ThreadModel, id: string): string | undefined {
  for (const t of model.turns) {
    const found = t.items.find((i) => i.id === id);
    if (found) return found.text;
  }
  return undefined;
}

function countEphemeralFlushReads(turns: readonly { items: ItemModel[] }[], onRead: () => void): void {
  for (const turn of turns) {
    for (const item of turn.items) {
      Object.defineProperty(item, "ephemeralFlush", {
        configurable: true,
        get() {
          onRead();
          return undefined;
        },
      });
    }
  }
}

function countRecordedEnumerations(model: ThreadModel, onEnumerate: () => void): void {
  const recorded = model.history?.turns[0];
  if (!recorded) throw new Error("Missing recorded turn");
  recorded.items = recorded.items.map(
    (item) =>
      new Proxy(item, {
        ownKeys(target) {
          onEnumerate();
          return Reflect.ownKeys(target);
        },
      }),
  );
}

function hydrate(turns: Turn[], options: Parameters<typeof read>[1] = {}): ThreadModel {
  return hydrateThread(read(turns, options), REF, NOW);
}

// Issues the next latest-window read the way the store does, returning the
// model that recorded it and the generation the request carries.
function issue(model: ThreadModel): [ThreadModel, number] {
  const issued = issueLatestWindowRead(model);
  return [issued.model, issued.requestGeneration];
}

describe("merging history by version", () => {
  test("a lower version is ignored and an equal one is a no-op", () => {
    const model = hydrate([turn("t1", 3, [item("t1", 2, { text: "current" })])]);
    const lower = applyNotification(model, updated([item("t1", 2, { text: "stale", version: 2 })]), NOW);
    expect(textOf(lower, itemKey("t1", 2))).toBe("current");
    const equal = applyNotification(model, updated([item("t1", 2, { text: "same version" })]), NOW);
    expect(equal.turns).toBe(model.turns);
    const higher = applyNotification(model, updated([item("t1", 2, { text: "newer", version: 9 })]), NOW);
    expect(textOf(higher, itemKey("t1", 2))).toBe("newer");
  });

  test("an update never removes an item", () => {
    const model = hydrate([turn("t1", 2, [item("t1", 0), item("t1", 1)])]);
    const next = applyNotification(model, updated([item("t1", 5)], [turn("t1", 6)]), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1), itemKey("t1", 5)]]]);
  });

  test("a row held without a transcript key takes the update that names it by its key", () => {
    const bare = item("t1", 2, { id: "call-1", text: "held", version: undefined });
    delete bare.transcriptKey;
    const model = hydrate([turn("t1", 3, [bare])]);
    const named = (index: number, text: string) => item("t1", 2, { id: "call-1", text, version: 2 + index });
    // The second row makes the merge look rows up by its index instead of a scan.
    const next = applyNotification(model, updated([item("t1", 5), named(1, "first"), named(2, "second")]), NOW);
    expect(shown(next)).toEqual([["t1", ["call-1", itemKey("t1", 5)]]]);
    expect(textOf(next, "call-1")).toBe("second");
  });

  test("turns merge by version too", () => {
    const model = hydrate([turn("t1", 4, [item("t1", 0)], "inProgress")]);
    const older = applyNotification(model, updated([], [turn("t1", 3, [], "failed")]), NOW);
    expect(older.turns[0]?.status).toBe("inProgress");
    const newer = applyNotification(model, updated([], [turn("t1", 5, [], "completed")]), NOW);
    expect(newer.turns[0]?.status).toBe("completed");
    expect(newer.turns[0]?.version).toBe(5);
  });

  test("items display by position and turns by their first item's position", () => {
    const model = hydrate([turn("t2", 11, [item("t2", 10)])]);
    const next = applyNotification(
      model,
      updated([item("t2", 12), item("t1", 3), item("t2", 11, { position: { entry: 12, item: 1 } })], [turn("t1", 4)]),
      NOW,
    );
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 3)]],
      ["t2", [itemKey("t2", 10), itemKey("t2", 11, 1), itemKey("t2", 12)]],
    ]);
  });

  test("an older page merges by version and never replaces newer held items", () => {
    const model = hydrate([turn("t2", 11, [item("t2", 10, { text: "live" })])]);
    const next = mergeOlderItemPage(
      model,
      page([turn("t1", 4, [item("t1", 3)]), turn("t2", 11, [item("t2", 10, { text: "old", version: 10 })])]),
    );
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 3)]],
      ["t2", [itemKey("t2", 10)]],
    ]);
    expect(textOf(next, itemKey("t2", 10))).toBe("live");
  });
});

describe("cleaning up temporary rows", () => {
  test("advances do not re-inspect unchanged item lists", () => {
    const initial = hydrate(
      [turn("t1", 2, [item("t1", 0), item("t1", 1)]), turn("t2", 3, [item("t2", 2)]), turn("t3", 5, [item("t3", 4)])],
      { length: 10 },
    );
    const untouched = initial.history?.turns ?? [];
    let cleanItemChecks = 0;
    countEphemeralFlushReads(untouched, () => {
      cleanItemChecks += 1;
    });

    // The first advancing append scans the unknown item lists and remembers them.
    let model = applyNotification(
      initial,
      updated([item("t4", 6)], [turn("t4", 7, [], "inProgress")], { length: 11 }),
      NOW,
    );
    expect(cleanItemChecks).toBe(4);
    for (const [index, turn] of untouched.entries()) expect(model.history?.turns[index]).toBe(turn);

    cleanItemChecks = 0;
    model = applyNotification(model, updated([item("t4", 8)], [], { length: 12 }), NOW);
    model = applyNotification(model, updated([item("t4", 10)], [], { length: 13 }), NOW);

    expect(cleanItemChecks).toBe(0);
    for (const [index, turn] of untouched.entries()) expect(model.history?.turns[index]).toBe(turn);
    expect(model.history?.turns.map((turn) => turn.id)).toEqual(["t1", "t2", "t3", "t4"]);
  });

  test("an advance drops temporary rows and emptied turns without disturbing survivors or a running overlay", () => {
    const model = hydrate(
      [
        turn("t1", 3, [item("t1", 0, { text: "a" }), item("t1", 2, { text: "b" })]),
        turn("temporary", 2, [
          item("temporary", 1, {
            type: "commandExecution",
            toolName: "communicate",
            status: "inProgress",
            ephemeralFlush: true,
          }),
        ]),
        turn("running", 5, [item("running", 4, { text: "started" })], "inProgress"),
      ],
      { activeTurnId: "running", length: 10 },
    );
    const initialTurns = model.history?.turns ?? [];
    const keptA = initialTurns[0]?.items[0];
    const keptB = initialTurns[0]?.items[1];
    const runningItem = initialTurns[2]?.items[0];
    if (!keptA || !keptB || !runningItem) throw new Error("fixture turns missing");

    const stream = streamOverlay("running", "r1", 0, "Hello");
    const withOverlay = applyNotification(model, upserted(stream), NOW);
    expect(shown(withOverlay)).toEqual([
      ["t1", [keptA.id, keptB.id]],
      ["temporary", [itemKey("temporary", 1)]],
      ["running", [runningItem.id, stream.key]],
    ]);

    const sameLength = applyNotification(
      withOverlay,
      updated(
        [
          item("t1", 6, {
            type: "commandExecution",
            toolName: "communicate",
            status: "inProgress",
            ephemeralFlush: true,
          }),
        ],
        [],
        { length: 10 },
      ),
      NOW,
    );
    expect(shown(sameLength).map(([id]) => id)).toEqual(["t1", "temporary", "running"]);
    expect(sameLength.history?.turns[0]?.items).not.toBe(initialTurns[0]?.items);
    expect(sameLength.history?.turns[0]?.items.map((item) => item.id)).toEqual([keptA.id, keptB.id, itemKey("t1", 6)]);

    const advanced = applyNotification(sameLength, updated([], [], { length: 11 }), NOW);
    expect(advanced.history?.turns.map((turn) => turn.id)).toEqual(["t1", "running"]);
    expect(advanced.history?.turns[0]?.items).toEqual([keptA, keptB]);
    expect(advanced.history?.turns[0]?.items[0]).toBe(keptA);
    expect(advanced.history?.turns[0]?.items[1]).toBe(keptB);
    expect(advanced.history?.turns[1]?.items[0]).toBe(runningItem);
    expect(advanced.overlay?.[stream.key]).toBeDefined();
    expect(shown(advanced)).toEqual([
      ["t1", [keptA.id, keptB.id]],
      ["running", [runningItem.id, stream.key]],
    ]);
  });
});

describe("the generation state machine", () => {
  test("an older-epoch update is discarded", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { epoch: 3 });
    const next = applyNotification(model, updated([item("t1", 4)], [], { epoch: 2 }), NOW);
    expect(shown(next)).toEqual(shown(model));
    expect(next.history?.invalidatedAtGeneration).toBeUndefined();
  });

  test("an update from a lower boot generation is ignored", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "4" });
    const next = applyNotification(model, updated([item("t1", 4)], [], { bootGeneration: "3" }), NOW);
    expect(shown(next)).toEqual(shown(model));
    expect(next.history?.invalidatedAtGeneration).toBeUndefined();
  });

  test("a higher boot generation invalidates, drops updates, and the next latest window replaces", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "1" });
    const invalid = applyNotification(model, updated([item("t1", 4)], [], { bootGeneration: "2" }), NOW);
    expect(invalid.history?.invalidatedAtGeneration).toBe(1);
    expect(shown(invalid)).toEqual(shown(model));
    const dropped = applyNotification(invalid, updated([item("t1", 5)], [], { bootGeneration: "2" }), NOW);
    expect(shown(dropped)).toEqual(shown(model));
    const overlayDropped = applyNotification(dropped, upserted(streamOverlay("t1", "r9", 0, "hi")), NOW);
    expect(overlayDropped.overlay).toEqual({});

    const [issued, generation] = issue(overlayDropped);
    const replaced = applyReadResponse(
      issued,
      read([turn("t9", 3, [item("t9", 2)])], { bootGeneration: "2", requestGeneration: generation }),
      NOW,
    );
    expect(shown(replaced)).toEqual([["t9", [itemKey("t9", 2)]]]);
    expect(replaced.history?.invalidatedAtGeneration).toBeUndefined();
    expect(replaced.history?.bootGeneration).toBe("2");
  });

  test("a latest window from another generation token replaces whole history", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)]), turn("t2", 3, [item("t2", 2)])], {
      bootGeneration: "daemonless",
    });
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t2", 3, [item("t2", 2)])], { bootGeneration: "7", requestGeneration: generation }),
      NOW,
    );
    expect(shown(next)).toEqual([["t2", [itemKey("t2", 2)]]]);
  });

  test("a resync push invalidates; the recovering read is dropped and the next one replaces", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { epoch: 0 });
    const [reading, recovering] = issue(model);
    const invalid = applyNotification(
      reading,
      { method: "evener/thread/resync", params: { threadId: THREAD_ID, ref: REF, bootGeneration: "1", epoch: 1 } },
      NOW,
    );
    expect(invalid.history?.invalidatedAtGeneration).toBe(recovering);
    // The read's cut was taken before the resync: it carries the older epoch.
    const stale = applyReadResponse(
      invalid,
      read([turn("t1", 5, [item("t1", 0), item("t1", 4)])], { epoch: 0, requestGeneration: recovering }),
      NOW,
    );
    expect(stale).toBe(invalid);
    const [reissued, fresh] = issue(stale);
    const replaced = applyReadResponse(
      reissued,
      read([turn("t1", 2, [item("t1", 1)])], { epoch: 1, requestGeneration: fresh }),
      NOW,
    );
    expect(shown(replaced)).toEqual([["t1", [itemKey("t1", 1)]]]);
    expect(replaced.history?.epoch).toBe(1);
  });

  test("a read with a newer epoch replaces instead of merging", () => {
    const model = hydrate([turn("t1", 2, [item("t1", 0), item("t1", 1)])], { epoch: 0 });
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t1", 3, [item("t1", 2)])], { epoch: 1, requestGeneration: generation }),
      NOW,
    );
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 2)]]]);
  });

  test("an update from another incarnation invalidates the thread", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])]);
    const next = applyNotification(model, updated([item("t1", 4)], [], { incarnation: "inc_b" }), NOW);
    expect(next.history?.invalidatedAtGeneration).toBe(1);
    expect(shown(next)).toEqual(shown(model));
  });
});

describe("request generations and incarnations", () => {
  test("request generations never reset, even when a read replaces history", () => {
    const model = hydrate([], { requestGeneration: 1 });
    const [first, one] = issue(model);
    const replaced = applyReadResponse(first, read([], { bootGeneration: "2", requestGeneration: one }), NOW);
    const [, two] = issue(replaced);
    expect([one, two]).toEqual([2, 3]);
  });

  test("a stale-generation response is discarded after a newer one applied", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { incarnation: "inc_a" });
    const [abandoned, older] = issue(model);
    const [issued, newer] = issue(abandoned);
    const applied = applyReadResponse(
      issued,
      read([turn("t5", 6, [item("t5", 5)])], { incarnation: "inc_b", requestGeneration: newer }),
      NOW,
    );
    expect(applied.history?.appliedGeneration).toBe(newer);
    // The slow response from the old incarnation must not overwrite the newer one.
    const late = applyReadResponse(
      applied,
      read([turn("t1", 1, [item("t1", 0)])], { incarnation: "inc_a", requestGeneration: older }),
      NOW,
    );
    expect(late).toBe(applied);
    expect(shown(late)).toEqual([["t5", [itemKey("t5", 5)]]]);
  });

  test("a latest window from a new incarnation replaces whole history", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)]), turn("t2", 3, [item("t2", 2)])]);
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t2", 3, [item("t2", 2, { text: "rebuilt" })])], {
        incarnation: "inc_b",
        requestGeneration: generation,
      }),
      NOW,
    );
    expect(shown(next)).toEqual([["t2", [itemKey("t2", 2)]]]);
    expect(textOf(next, itemKey("t2", 2))).toBe("rebuilt");
    expect(next.history?.incarnation).toBe("inc_b");
  });

  test("a same-incarnation response with a shorter length is discarded", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { length: 500 });
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t1", 3, [item("t1", 0), item("t1", 2)])], { length: 400, requestGeneration: generation }),
      NOW,
    );
    expect(next).toBe(issued);
  });

  test("a live latest window merges by version and keeps older pages", () => {
    const model = mergeOlderItemPage(
      hydrate([turn("t2", 3, [item("t2", 2, { text: "held" })])], { olderCursor: "c1" }),
      page([turn("t1", 1, [item("t1", 0)])]),
    );
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t2", 4, [item("t2", 2, { text: "held", version: 2 }), item("t2", 3)])], {
        length: 150,
        requestGeneration: generation,
      }),
      NOW,
    );
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [itemKey("t2", 2), itemKey("t2", 3)]],
    ]);
    expect(next.history?.length).toBe(150);
  });

  test("backfill pages accumulate in any order and drop when their snapshot is older", () => {
    const model = hydrate([turn("t3", 5, [item("t3", 4)])], { length: 500 });
    const newerPage = mergeOlderItemPage(model, page([turn("t2", 3, [item("t2", 2)])], { length: 600 }));
    const olderPage = mergeOlderItemPage(newerPage, page([turn("t1", 1, [item("t1", 0)])], { length: 500 }));
    expect(shown(olderPage).map(([id]) => id)).toEqual(["t1", "t2", "t3"]);
    const shorter = mergeOlderItemPage(olderPage, page([turn("t0", 1, [item("t0", 0)])], { length: 400 }));
    expect(shorter.turns).toBe(olderPage.turns);
  });

  // The held length never advances from a page (spec's "Backfill
  // accumulation" follow-up): a page's snapshot length is the transcript
  // length the index had at read time, not a promise everything through it
  // was delivered -- Before only returns items older than the cursor, so a
  // page can carry a longer length than held without carrying the live
  // items created in between. Advancing held to it would make the next
  // latest-window read's heldSnapshot claim completeness through a length
  // whose in-between changes it never saw, and ChangedSince would then skip
  // them silently. Only a latest-window read verifies completeness up to a
  // length, so only that advances held; pageDisposition keeps comparing
  // against that one true watermark, never one a page pushed forward.
  test("the held length never advances from a backfill page, even a longer one", () => {
    const model = hydrate([turn("t3", 5, [item("t3", 4)])], { length: 500 });
    const grown = mergeOlderItemPage(model, page([turn("t2", 3, [item("t2", 2)])], { length: 600 }));
    expect(grown.history?.length).toBe(500);
    // A page between the original held length and the longer one above
    // still merges: the comparison never moved.
    const another = mergeOlderItemPage(grown, page([turn("t1", 1, [item("t1", 0)])], { length: 550 }));
    expect(shown(another).map(([id]) => id)).toEqual(["t1", "t2", "t3"]);
    expect(another.history?.length).toBe(500);
  });

  test("pages of a newly seen incarnation wait for its latest window; others are discarded", () => {
    const model = hydrate([turn("t3", 5, [item("t3", 4)])], { incarnation: "inc_a" });
    const invalid = applyNotification(model, updated([item("t3", 6)], [], { incarnation: "inc_b" }), NOW);
    const first = mergeOlderItemPage(invalid, page([turn("t1", 1, [item("t1", 0)])], { incarnation: "inc_b" }));
    const deferred = mergeOlderItemPage(first, page([turn("t2", 3, [item("t2", 2)])], { incarnation: "inc_b" }));
    const discarded = mergeOlderItemPage(deferred, page([turn("t0", 1, [item("t0", 0)])], { incarnation: "inc_c" }));
    expect(shown(discarded)).toEqual(shown(model));
    const [issued, generation] = issue(discarded);
    const replaced = applyReadResponse(
      issued,
      read([turn("t3", 7, [item("t3", 4), item("t3", 6)])], { incarnation: "inc_b", requestGeneration: generation }),
      NOW,
    );
    expect(shown(replaced)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [itemKey("t2", 2)]],
      ["t3", [itemKey("t3", 4), itemKey("t3", 6)]],
    ]);
  });
});

describe("authoritative (daemonless) reads", () => {
  const daemonless = { bootGeneration: "daemonless", authoritative: true } as const;

  test("a latest window drops held items past it and keeps older pages", () => {
    const model = mergeOlderItemPage(
      hydrate([turn("t2", 4, [item("t2", 2), item("t2", 3)]), turn("t3", 5, [item("t3", 4)])], daemonless),
      page([turn("t1", 1, [item("t1", 0)])], daemonless),
    );
    const [issued, generation] = issue(model);
    // The file was rewritten past entry 2 within the same snapshot lineage.
    const next = applyReadResponse(
      issued,
      read([turn("t2", 3, [item("t2", 2, { text: "authoritative" })])], {
        ...daemonless,
        length: 120,
        requestGeneration: generation,
      }),
      NOW,
    );
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [itemKey("t2", 2)]],
    ]);
    expect(textOf(next, itemKey("t2", 2))).toBe("authoritative");
  });

  test("a page replaces the items in its own position range", () => {
    const model = hydrate([turn("t1", 3, [item("t1", 0), item("t1", 1), item("t1", 2)])], daemonless);
    const next = mergeOlderItemPage(
      model,
      page([turn("t1", 3, [item("t1", 0, { text: "page" }), item("t1", 2, { text: "page" })])], daemonless),
    );
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 2)]]]);
    expect(textOf(next, itemKey("t1", 0))).toBe("page");
  });

  test("changes refresh a held tool item outside the window", () => {
    const tool = item("t1", 0, { type: "commandExecution", callId: "call_1", status: "inProgress", text: undefined });
    const model = mergeOlderItemPage(
      hydrate([turn("t2", 6, [item("t2", 5)])], daemonless),
      page([turn("t1", 1, [tool])], daemonless),
    );
    const [issued, generation] = issue(model);
    const next = applyReadResponse(
      issued,
      read([turn("t2", 6, [item("t2", 5)])], {
        ...daemonless,
        requestGeneration: generation,
        changes: {
          items: [{ ...tool, status: "completed", output: "done", version: 4, completedAtEntry: 4 }],
        },
      }),
      NOW,
    );
    const refreshed = next.turns.find((t) => t.id === "t1")?.items[0];
    expect(refreshed?.status).toBe("completed");
    expect(refreshed?.output).toBe("done");
  });
});

test("hydrated read changes obey held-only merge and stale or replacement identity gates", () => {
  const tool = item("t1", 0, { type: "commandExecution", callId: "call_1", status: "inProgress", text: undefined });
  const model = mergeOlderItemPage(hydrate([turn("t2", 6, [item("t2", 5)])]), page([turn("t1", 1, [tool])]));
  const changes: HistoryChanges = {
    items: [{ ...tool, status: "completed", output: "finished", version: 101 }, item("unloaded", 2)],
  };
  const fresh = hydrate([turn("t2", 6, [item("t2", 5)])], { length: 101 });
  const next = applyReadModel(model, fresh, changes);
  expect(shown(next)).toEqual([
    ["t1", [itemKey("t1", 0)]],
    ["t2", [itemKey("t2", 5)]],
  ]);
  expect(next.turns[0]?.items[0]).toMatchObject({ status: "completed", output: "finished" });
  expect(applyReadModel(model, hydrate([], { length: 99 }), changes)).toBe(model);
  const replacement = applyReadModel(
    model,
    hydrate([turn("new", 1, [item("new", 0)])], { incarnation: "inc_new" }),
    changes,
  );
  expect(shown(replacement)).toEqual([["new", [itemKey("new", 0)]]]);
});

describe("the live overlay", () => {
  test("a stream takes deltas, a reset drops its attempt, and the next attempt streams anew", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const first = streamOverlay("t1", "r1", 0, "Hel");
    let next = applyNotification(model, upserted(first), NOW);
    next = applyNotification(next, delta(first.key, "lo"), NOW);
    expect(textOf(next, first.key)).toBe("Hello");
    next = applyNotification(
      next,
      { method: "overlay/reset", params: { threadId: THREAD_ID, ref: REF, streamId: "r1/0" } },
      NOW,
    );
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0)]]]);
    const second = streamOverlay("t1", "r1", 1, "Hi");
    next = applyNotification(next, upserted(second), NOW);
    next = applyNotification(next, delta(first.key, " stale"), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), second.key]]]);
    expect(textOf(next, second.key)).toBe("Hi");
  });

  test("a stream's displayed item carries pendingText, so a live agentMessage/reasoning renderer has chunks to join", () => {
    // AgentMessageItem/RawItemView only render a live (status inProgress)
    // item from item.pendingText, never item.text (item.pendingText is a
    // client-only field with no wire counterpart - types.gen.ts's ThreadItem
    // has no such field - so an overlay stream's wire item can never carry it
    // itself; the display conversion has to mint it).
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const stream = streamOverlay("t1", "r1", 0, "Hel");
    let next = applyNotification(model, upserted(stream), NOW);
    next = applyNotification(next, delta(stream.key, "lo"), NOW);
    const shownItem = next.turns[0]?.items[1];
    expect(shownItem?.pendingText).toEqual(["Hello"]);
  });

  test("a stream is covered once history holds its round, and later deltas are ignored", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const stream = streamOverlay("t1", "r1", 0, "Hello");
    let next = applyNotification(model, upserted(stream), NOW);
    next = applyNotification(next, updated([item("t1", 1, { text: "Hello there", roundId: "r1" })]), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1)]]]);
    expect(next.overlay).toEqual({});
    const late = applyNotification(next, delta(stream.key, " late"), NOW);
    expect(shown(late)).toEqual(shown(next));
    const reupserted = applyNotification(next, upserted(stream), NOW);
    expect(reupserted.overlay).toEqual({});
  });

  test("a preview survives the ASSISTANT item and goes with the COMMUNICATE item", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const preview: OverlayItem = {
      key: "preview:call_c",
      kind: "preview",
      turnId: "t1",
      roundId: "r1",
      streamId: "r1/0",
      callId: "call_c",
      item: { type: "agentMessage", id: "preview:call_c", turnId: "t1", callId: "call_c", text: "Dear user" },
    };
    let next = applyNotification(model, upserted(preview), NOW);
    next = applyNotification(next, updated([item("t1", 1, { type: "reasoning", roundId: "r1" })]), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1), preview.key]]]);
    next = applyNotification(next, updated([item("t1", 2, { callId: "call_c", text: "Dear user, done" })]), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1), itemKey("t1", 2)]]]);
  });

  test("quiet_yield with matching callId covers only its preview while keeping other round previews", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const makePreview = (callId: string): OverlayItem => ({
      key: `preview:${callId}`,
      kind: "preview",
      turnId: "t1",
      roundId: "r1",
      streamId: "r1/0",
      callId,
      item: { type: "agentMessage", id: `preview:${callId}`, turnId: "t1", callId, text: `Preview ${callId}` },
    });
    let next = applyNotification(model, upserted(makePreview("call_q")), NOW);
    next = applyNotification(next, upserted(makePreview("call_other")), NOW);
    next = applyNotification(
      next,
      updated([
        item("t1", 1, {
          type: "systemMessage",
          eventKind: "quiet_yield",
          callId: "call_q",
          text: "Ended turn quietly",
        }),
      ]),
      NOW,
    );
    expect(Object.keys(next.overlay ?? {})).toEqual(["preview:call_other"]);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1), "preview:call_other"]]]);
  });

  test("a tool overlay is laid over its in-progress history item and dropped once it completes", () => {
    const historyKey = itemKey("t1", 1);
    const tool = item("t1", 1, { type: "commandExecution", callId: "call_1", status: "inProgress", text: undefined });
    const model = hydrate([turn("t1", 2, [item("t1", 0), tool], "inProgress")], { activeTurnId: "t1" });
    const overlayItem = toolOverlay("t1", "r1", historyKey, "line 1\n");
    let next = applyNotification(model, upserted(overlayItem), NOW);
    next = applyNotification(next, delta(overlayItem.key, "line 2\n", "output"), NOW);
    const laid = next.turns[0]?.items[1];
    expect(laid?.id).toBe(historyKey);
    expect(laid?.version).toBe(2);
    expect(laid?.output).toBe("line 1\nline 2\n");
    expect(laid?.status).toBe("inProgress");

    next = applyNotification(
      next,
      updated([{ ...tool, status: "completed", output: "recorded", version: 4, completedAtEntry: 4 }]),
      NOW,
    );
    expect(next.overlay).toEqual({});
    expect(next.turns[0]?.items[1]?.output).toBe("recorded");
    expect(next.turns[0]?.items[1]?.overlayKey).toBeUndefined();
  });

  test("a settled write_file overlay alone shows its corrected arguments", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const overlayItem = toolOverlay("t1", "r1", "unheld", "wrote 5 bytes to notes.txt");
    overlayItem.item.toolName = "write_file";
    overlayItem.item.argumentsJson = '{"file_path":"notes.txt","content":"hello"}';
    overlayItem.item.status = "completed";
    const next = applyNotification(model, upserted(overlayItem), NOW);
    const shown = next.turns[0]?.items.find((i) => i.callId === "call_1");
    expect(parseArgs(shown?.argumentsJSON)).toMatchObject({ file_path: "notes.txt", content: "hello" });
  });

  test("a settled write_file overlay replaces its recorded opener's arguments", () => {
    const historyKey = itemKey("t1", 1);
    // The recorded opener's JSON is truncated: its object never closes.
    const openerArguments = '{"file_path":"notes.txt","content":"hello"';
    const opener = item("t1", 1, {
      type: "commandExecution",
      callId: "call_1",
      toolName: "write_file",
      status: "inProgress",
      argumentsJson: openerArguments,
    });
    const model = hydrate([turn("t1", 2, [item("t1", 0), opener], "inProgress")], { activeTurnId: "t1" });
    const overlayItem = toolOverlay("t1", "r1", historyKey, "wrote 5 bytes to notes.txt");
    overlayItem.item.toolName = "write_file";
    overlayItem.item.argumentsJson = '{"file_path":"notes.txt","content":"hello"}';
    overlayItem.item.status = "completed";
    const next = applyNotification(model, upserted(overlayItem), NOW);
    const laid = next.turns[0]?.items[1];
    expect(parseArgs(laid?.argumentsJSON)).toMatchObject({ file_path: "notes.txt", content: "hello" });
    const held = next.history?.turns.flatMap((t) => t.items).find((row) => row.transcriptKey === historyKey);
    expect(held?.argumentsJSON).toBe(openerArguments);
  });

  test("overlay/end drops the round's streams, previews and tools but keeps notices", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    let next = applyNotification(model, upserted(streamOverlay("t1", "r1", 0, "partial")), NOW);
    next = applyNotification(next, upserted(toolOverlay("t1", "r1", "tool-without-history", "")), NOW);
    next = applyNotification(next, upserted(noticeOverlay(0, 1, "t1")), NOW);
    next = applyNotification(
      next,
      { method: "overlay/end", params: { threadId: THREAD_ID, ref: REF, roundId: "r1" } },
      NOW,
    );
    expect(Object.keys(next.overlay ?? {})).toEqual(["notice:0"]);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), "notice:0"]]]);
  });

  test.each(["interrupted", "warning"] as const)(
    "native Stop recovery absorbs a laid %s notice before re-seating overlay",
    (eventKind) => {
      const recorded = turn("t1", 1, [item("t1", 0)], "inProgress");
      const notice = noticeOverlay(11, 1, "t1");
      notice.item.eventKind = eventKind;
      const unrelated = noticeOverlay(12, 1, "t1");
      let next = hydrate([recorded], { activeTurnId: "t1" });
      next = applyNotification(
        next,
        {
          method: "thread/queueChanged",
          params: { threadId: THREAD_ID, ref: REF, queue: { revision: 1, depth: 1, ids: ["queued-1"] } },
        },
        NOW,
      );
      next = applyNotification(next, upserted(streamOverlay("t1", "r1", 0, "partial")), NOW);
      next = applyNotification(next, upserted(notice), NOW);
      next = applyNotification(
        next,
        {
          method: "overlay/end",
          params: { threadId: THREAD_ID, ref: REF, roundId: "r1" },
        },
        NOW,
      );
      expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), notice.key]]]);
      expect(next.history?.turns[0]?.items.map((item) => item.id)).toEqual([itemKey("t1", 0)]);

      // Stop's uncertain-delivery reconciliation rereads the same session. The
      // daemon holds the notice in overlay, never among the recorded wire items.
      const fresh = hydrate([recorded], { overlay: [notice] });
      next = applyReadModel(next, fresh);
      const laid = next.turns[0]?.items.find((item) => item.id === notice.key);
      expect(laid).toBeDefined();
      expect(laid?.transcriptKey).toBeUndefined();
      expect(next.overlay?.[notice.key]).toBe(notice);
      if (!next.history) throw new Error("missing history");
      // mobile-native/src/conversation/state/conversation.ts's rehydrate calls
      // withSyncedHistoryTurns with these already-laid display turns.
      next = { ...next, history: { ...next.history, turns: next.turns } };
      next = applyNotification(next, upserted(unrelated), NOW);

      expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), notice.key, unrelated.key]]]);
      expect(next.overlay?.[notice.key]).toBeUndefined();
      expect(next.overlay?.[unrelated.key]).toBe(unrelated);
      expect(next.turns[0]?.items.find((item) => item.id === notice.key)).toBe(laid);
      expect(next.history?.turns[0]?.items.filter((item) => item.id === notice.key)).toEqual([laid]);
    },
  );

  test.each(["history-first", "overlay-first", "read"])(
    "recorded notice identity wins across turns via %s",
    (delivery) => {
      const notice = noticeOverlay(11, 1, "t1");
      notice.item = { ...notice.item, id: "live-notice-id", transcriptKey: "notice-identity" };
      const recorded = item("t2", 1, {
        type: "systemMessage",
        id: "recorded-notice-id",
        transcriptKey: "notice-identity",
      });
      const firstTurn = turn("t1", 1, [item("t1", 0)]);
      let next = hydrate([firstTurn]);
      if (delivery === "history-first") {
        next = applyNotification(next, updated([recorded]), NOW);
        next = applyNotification(next, upserted(notice), NOW);
      } else if (delivery === "overlay-first") {
        next = applyNotification(next, upserted(notice), NOW);
        next = applyNotification(next, updated([recorded]), NOW);
      } else {
        next = hydrate([firstTurn, turn("t2", 2, [recorded])], { overlay: [notice] });
      }
      expect(shown(next)).toEqual([
        ["t1", [itemKey("t1", 0)]],
        ["t2", [recorded.id]],
      ]);
      expect(next.overlay).toEqual({});
      expect(next.turns).toBe(next.history?.turns);
    },
  );

  test("distinct recorded steering and memory-context items do not cover a live notice", () => {
    const notice = noticeOverlay(11, 1, "t1");
    const steering = item("t1", 1, { type: "steering", steeringKind: "interrupted", text: notice.item.text });
    const memory = item("t1", 2, { type: "systemMessage", eventKind: "memory-context", text: notice.item.text });
    const next = hydrate([turn("t1", 3, [item("t1", 0), steering, memory])], { overlay: [notice] });
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), notice.key, steering.id, memory.id]]]);
    expect(next.overlay?.[notice.key]).toBe(notice);
  });

  test("overlay/end drops uncovered slots for the shared reducer default", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const text = streamOverlay("t1", "r1", 0, "pending text");
    const reasoning: OverlayItem = {
      ...streamOverlay("t1", "r1", 1, "pending reasoning"),
      key: "stream:r1/1:reasoning",
      item: { type: "reasoning", id: "reasoning-live", turnId: "t1", roundId: "r1", text: "pending reasoning" },
    };
    const preview: OverlayItem = {
      key: "preview:call_c",
      kind: "preview",
      turnId: "t1",
      roundId: "r1",
      streamId: "r1/1",
      callId: "call_c",
      item: { type: "agentMessage", id: "preview:call_c", turnId: "t1", callId: "call_c", text: "preview" },
    };
    const toolHistoryKey = itemKey("t1", 4);
    const tool = toolOverlay("t1", "r1", toolHistoryKey, "running output");
    let next = [text, reasoning, preview, tool].reduce(
      (current, overlayItem) => applyNotification(current, upserted(overlayItem), NOW),
      model,
    );

    next = applyNotification(
      next,
      { method: "overlay/end", params: { threadId: THREAD_ID, ref: REF, roundId: "r1" } },
      NOW,
    );
    expect(next.overlay).toEqual({});

    next = applyNotification(
      next,
      updated([
        item("t1", 1, { roundId: "r1", text: "recorded text" }),
        item("t1", 2, { type: "reasoning", roundId: "r1", text: "recorded reasoning" }),
        item("t1", 3, { callId: "call_c", text: "recorded preview" }),
        item("t1", 4, {
          type: "commandExecution",
          callId: "call_1",
          text: undefined,
          output: "recorded output",
          status: "completed",
          completedAtEntry: 5,
        }),
      ]),
      NOW,
    );
    expect(next.overlay).toEqual({});
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0), itemKey("t1", 1), itemKey("t1", 2), itemKey("t1", 3), itemKey("t1", 4)]],
    ]);
  });

  test("history-before-end retires a covered stream once and leaves no overlay to erase", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const stream = streamOverlay("t1", "r1", 0, "text");
    let next = applyNotification(model, upserted(stream), NOW);
    next = applyNotification(next, updated([item("t1", 1, { roundId: "r1", text: "recorded" })]), NOW);
    expect(next.overlay).toEqual({});
    const ended = applyNotification(
      next,
      { method: "overlay/end", params: { threadId: THREAD_ID, ref: REF, roundId: "r1" } },
      NOW,
    );
    expect(ended.overlay).toEqual({});
    expect(shown(ended)).toEqual(shown(next));
  });

  test("a read replaces the overlay with its own", () => {
    const model = applyNotification(
      hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" }),
      upserted(streamOverlay("t1", "r1", 0, "old")),
      NOW,
    );
    const [issued, generation] = issue(model);
    const fresh = streamOverlay("t1", "r2", 0, "new");
    const next = applyReadResponse(
      issued,
      read([turn("t1", 1, [item("t1", 0)], "inProgress")], {
        requestGeneration: generation,
        overlay: [fresh],
        activeTurnId: "t1",
      }),
      NOW,
    );
    expect(Object.keys(next.overlay ?? {})).toEqual([fresh.key]);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), fresh.key]]]);
  });

  test("a stream for a turn history does not hold yet gets a placeholder turn", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])]);
    expect(shown(model)).toEqual([["t1", [itemKey("t1", 0)]]]);
    const stream = streamOverlay("t2", "r1", 0, "thinking");
    const next = applyNotification(model, upserted(stream), NOW);
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [stream.key]],
    ]);
  });

  test("notices display at their anchors, ordered among the items of two turns by sub", () => {
    const model = hydrate([
      turn("t1", 2, [item("t1", 0), item("t1", 1)]),
      turn("t2", 4, [item("t2", 2), item("t2", 3)], "inProgress"),
    ]);
    let next = model;
    // Two notices after entry 1 (t1's last), one after entry 2 (t2's first).
    for (const notice of [noticeOverlay(2, 3, "t2"), noticeOverlay(1, 2, "t1"), noticeOverlay(0, 2, "t1")]) {
      next = applyNotification(next, upserted(notice), NOW);
    }
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0), itemKey("t1", 1), "notice:0", "notice:1"]],
      ["t2", [itemKey("t2", 2), "notice:2", itemKey("t2", 3)]],
    ]);
  });

  test("an anchored notice stays in the settled prefix while its turn streams and records a reply", () => {
    const notice = noticeOverlay(0, 1, "t1");
    const sha = "a".repeat(64);
    notice.item.images = [{ type: "image", metadata: { sha } }];
    const start = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1", overlay: [notice] });
    const held = start.turns[0]?.items[1];
    expect(held?.images?.[0]?.src).toBe(`/s/sess_h/images/${sha}`);
    const reply = streamOverlay("t1", "r1", 0, "a");
    const streaming = applyNotification(start, upserted(reply), NOW);
    const extended = applyNotification(streaming, delta(reply.key, "b"), NOW);
    expect(textOf(extended, reply.key)).toBe("ab");
    const recorded = applyNotification(extended, updated([item("t1", 1, { roundId: "r1" })]), NOW);
    expect(shown(recorded)).toEqual([["t1", [itemKey("t1", 0), notice.key, itemKey("t1", 1)]]]);
    for (const frame of [streaming, extended, recorded]) expect.soft(frame.turns[0]?.items[1]).toBe(held);

    const other = read([turn("t1", 1, [item("t1", 0)])], { overlay: [notice] });
    other.thread.sessionId = "other";
    const rerouted = hydrateThread(other, REF, NOW);
    expect(rerouted.turns[0]?.items[1]?.images?.[0]?.src).toBe(`/s/other/images/${sha}`);
    const moved = applyNotification(recorded, upserted(noticeOverlay(0, 2, "t1")), NOW);
    expect(shown(moved)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 1), notice.key]]]);
  });

  test("a notice anchored before the loaded window waits for its page, then shows once at its turn", () => {
    // The anchor follows entry 5 on t_old, but the model holds only a tail
    // starting at entry 51. The first visible turn is no evidence of the
    // notice's owner.
    const notice = noticeOverlay(0, 5, "t_old");
    const model = hydrate([turn("t_new", 51, [item("t_new", 50)])], { overlay: [notice] });
    expect(shown(model)).toEqual([["t_new", [itemKey("t_new", 50)]]]);
    expect(model.overlay?.[notice.key]).toBe(notice);

    const placed = mergeOlderItemPage(model, page([turn("t_old", 5, [item("t_old", 0), item("t_old", 4)])]));
    expect(placed.turns.flatMap((t) => t.items).filter((i) => i.id === notice.key)).toHaveLength(1);
    expect(shown(placed)).toEqual([
      ["t_old", [itemKey("t_old", 0), itemKey("t_old", 4), notice.key]],
      ["t_new", [itemKey("t_new", 50)]],
    ]);

    // Later success on the newer turn neither moves nor copies the notice.
    const later = applyNotification(placed, updated([item("t_new", 51, { text: "success" })]), NOW);
    expect(shown(later)[0]).toEqual(shown(placed)[0]);
    expect(later.turns.flatMap((t) => t.items).filter((i) => i.id === notice.key)).toHaveLength(1);
  });

  test("a notice before any recorded entry waits while the prelude is outside the window", () => {
    const notice = noticeOverlay(0, 0, "");
    const tail = hydrate([turn("t_new", 51, [item("t_new", 50)])], { overlay: [notice] });
    expect(shown(tail)).toEqual([["t_new", [itemKey("t_new", 50)]]]);

    const prelude = item("turn_system", 0, {
      type: "systemMessage",
      eventKind: "system_prompt",
      position: { entry: 0, item: 0 },
    });
    const placed = mergeOlderItemPage(tail, page([turn("turn_system", 1, [prelude])]));
    expect(shown(placed)).toEqual([
      ["turn_system", [prelude.id, notice.key]],
      ["t_new", [itemKey("t_new", 50)]],
    ]);
  });

  test("a notice before any recorded entry shows at the start of the loaded transcript", () => {
    const notice = noticeOverlay(0, 0, "");
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { overlay: [notice] });
    expect(shown(model)).toEqual([["t1", [notice.key, itemKey("t1", 0)]]]);
  });

  test("a startup notice waits when a truncated window omits the prelude behind it", () => {
    // The warning was emitted before any recorded entry, so it anchors at
    // entry 0. The read truncated the prelude behind a real older cursor, so
    // the oldest loaded entry is 1. Entry 1 alone does not make this window
    // the transcript's beginning.
    const notice = noticeOverlay(0, 0, "");
    const tail = hydrate([turn("t1", 1, [item("t1", 0)])], {
      overlay: [notice],
      olderCursor: "cursor_before_prelude",
    });
    expect(shown(tail)).toEqual([["t1", [itemKey("t1", 0)]]]);
    expect(tail.overlay?.[notice.key]).toBe(notice);

    const prelude = item("turn_system", 0, {
      type: "systemMessage",
      eventKind: "system_prompt",
      position: { entry: 0, item: 0 },
    });
    const placed = mergeOlderItemPage(tail, page([turn("turn_system", 1, [prelude])]));
    expect(shown(placed)).toEqual([
      ["turn_system", [prelude.id, notice.key]],
      ["t1", [itemKey("t1", 0)]],
    ]);
  });

  test("a running turn's warning with no recorded predecessor stays on the running turn", () => {
    const notice = noticeOverlay(0, 5, "t_running");
    const model = hydrate([turn("t_old", 51, [item("t_old", 50)])], {
      overlay: [notice],
      activeTurnId: "t_running",
    });
    expect(shown(model)).toEqual([
      ["t_old", [itemKey("t_old", 50)]],
      ["t_running", [notice.key]],
    ]);
  });

  test("a turnless historical notice is not adopted by an unrelated running turn", () => {
    // The notice was emitted while no turn ran, so it names no turn. A newer
    // unrelated turn running now is no evidence of where the notice belongs.
    const notice = noticeOverlay(0, 5, "");
    const model = hydrate([turn("t_new", 51, [item("t_new", 50)])], {
      overlay: [notice],
      activeTurnId: "t_running",
    });
    expect(shown(model)).toEqual([["t_new", [itemKey("t_new", 50)]]]);
    expect(model.overlay?.[notice.key]).toBe(notice);

    const placed = mergeOlderItemPage(model, page([turn("t_old", 5, [item("t_old", 0), item("t_old", 4)])]));
    expect(shown(placed)).toEqual([
      ["t_old", [itemKey("t_old", 0), itemKey("t_old", 4), notice.key]],
      ["t_new", [itemKey("t_new", 50)]],
    ]);
    expect(
      shown(placed)
        .flatMap(([, ids]) => ids)
        .filter((id) => id === notice.key),
    ).toHaveLength(1);
  });

  test("a turnless prelude notice with an unrelated running turn stays at the transcript start", () => {
    const notice = noticeOverlay(0, 0, "");
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], {
      overlay: [notice],
      activeTurnId: "t_running",
    });
    expect(shown(model)).toEqual([["t1", [notice.key, itemKey("t1", 0)]]]);
  });

  test("a turnless prelude notice with no loaded turns and an unrelated running turn stays at the start", () => {
    const notice = noticeOverlay(0, 0, "");
    const model = hydrate([], { overlay: [notice], activeTurnId: "t_running" });
    expect(shown(model)).toEqual([[SYSTEM_PRELUDE_TURN_ID, [notice.key]]]);
  });

  test("a notice naming its own partially loaded turn stays in that turn", () => {
    // The notice names t_old, whose loaded fragment starts after the anchor.
    // An unrelated running turn changes nothing.
    const notice = noticeOverlay(0, 5, "t_old");
    const model = hydrate([turn("t_old", 51, [item("t_old", 50)]), turn("t_new", 60, [item("t_new", 59)])], {
      overlay: [notice],
      activeTurnId: "t_running",
    });
    expect(shown(model)).toEqual([
      ["t_old", [notice.key, itemKey("t_old", 50)]],
      ["t_new", [itemKey("t_new", 59)]],
    ]);
  });

  test.each([false, true])("streaming a reply does not re-enumerate recorded tools (timings: %s)", (timings) => {
    const tools = Array.from({ length: 100 }, (_, i) =>
      item("t1", i, { type: "commandExecution", callId: `c${i}`, text: undefined, output: "x", status: "completed" }),
    );
    const model = hydrate([turn("t1", tools.length, tools, "inProgress")], { activeTurnId: "t1" });
    let enumerations = 0;
    countRecordedEnumerations(model, () => enumerations++);
    const stream = streamOverlay("t1", "r1", 0, "");
    let live = applyNotification(model, upserted(stream), NOW);
    const notice = noticeOverlay(1, 50, "t1");
    notice.item.eventKind = "round_timings";
    if (timings) live = applyNotification(live, upserted(notice), NOW);
    enumerations = 0;
    for (let i = 0; i < 20; i++) live = applyNotification(live, delta(stream.key, "a"), NOW);
    expect(textOf(live, stream.key)).toBe("a".repeat(20));
    const ids = tools.map((tool) => tool.id);
    if (timings) ids.splice(50, 0, notice.key);
    expect(shown(live)).toEqual([["t1", [...ids, stream.key]]]);
    expect(enumerations).toBe(0);
    expect(shown(pruneBackgroundHistoryBodies(live))).toEqual([
      ["t1", timings ? [notice.key, stream.key] : [stream.key]],
    ]);
  });

  test("starting a tool and streaming its output do not re-enumerate earlier commands", () => {
    const settled = item("t1", 0, {
      type: "commandExecution",
      callId: "call_0",
      text: undefined,
      output: "done",
      status: "completed",
    });
    const model = hydrate([turn("t1", 1, [settled], "inProgress")], { activeTurnId: "t1" });
    let enumerations = 0;
    countRecordedEnumerations(model, () => enumerations++);
    const tool = item("t1", 1, { type: "commandExecution", callId: "call_1", text: undefined, status: "inProgress" });
    const overlay = toolOverlay("t1", "r1", tool.id, "first");
    let live = applyNotification(model, updated([tool]), NOW);
    live = applyNotification(live, upserted(overlay), NOW);
    live = applyNotification(live, delta(overlay.key, " second", "output"), NOW);
    expect(live.turns[0]?.items.map((row) => row.output)).toEqual([settled.output, "first second"]);
    expect(enumerations).toBe(0);
    expect(shown(pruneBackgroundHistoryBodies(live))).toEqual([["t1", [tool.id]]]);
  });

  test("an overlay delta leaves every other turn's reference untouched", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)]), turn("t2", 3, [item("t2", 2)], "inProgress")], {
      activeTurnId: "t2",
    });
    const stream = streamOverlay("t2", "r1", 0, "a");
    const streaming = applyNotification(model, upserted(stream), NOW);
    const next = applyNotification(streaming, delta(stream.key, "b"), NOW);
    expect(next.turns[0]).toBe(model.turns[0]);
    expect(next.turns[1]).not.toBe(streaming.turns[1]);
    expect(textOf(next, stream.key)).toBe("ab");
  });
});

describe("failed history", () => {
  test("a failed read keeps history, stops merges, keeps the overlay live, and a later read recovers", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const [reading, generation] = issue(model);
    const failed = applyHistoryReadFailure(reading, "thread history failed at entry 7", generation);
    expect(failed.history?.failed).toBe("thread history failed at entry 7");
    expect(shown(failed)).toEqual(shown(model));
    const unmerged = applyNotification(failed, updated([item("t1", 3)]), NOW);
    expect(shown(unmerged)).toEqual(shown(model));
    const stream = streamOverlay("t1", "r1", 0, "still live");
    const live = applyNotification(unmerged, upserted(stream), NOW);
    expect(shown(live)).toEqual([["t1", [itemKey("t1", 0), stream.key]]]);

    const [issued, next] = issue(live);
    const recovered = applyReadResponse(
      issued,
      read([turn("t1", 4, [item("t1", 0), item("t1", 3)])], { epoch: 1, requestGeneration: next }),
      NOW,
    );
    expect(recovered.history?.failed).toBeUndefined();
    expect(shown(recovered)).toEqual([["t1", [itemKey("t1", 0), itemKey("t1", 3)]]]);
  });
});

describe("superseded read failures", () => {
  function resync(epoch: number): AnyNotification {
    return { method: "evener/thread/resync", params: { threadId: THREAD_ID, ref: REF, bootGeneration: "1", epoch } };
  }

  test("a failure of a read a later resync superseded leaves the thread invalid", () => {
    const model = applyNotification(hydrate([turn("t1", 1, [item("t1", 0)])]), resync(1), NOW);
    const [reading, generation] = issue(model);
    const rearmed = applyNotification(reading, resync(2), NOW);
    const failed = applyHistoryReadFailure(rearmed, "thread history failed at entry 7", generation);
    expect(failed).toBe(rearmed);
    expect(failed.history?.invalidatedAtGeneration).toBe(generation);
    expect(failed.history?.failed).toBeUndefined();
  });

  test("a failure older than the newest issued read is ignored", () => {
    const [abandoned, older] = issue(hydrate([turn("t1", 1, [item("t1", 0)])]));
    const [issued] = issue(abandoned);
    expect(applyHistoryReadFailure(issued, "late", older)).toBe(issued);
  });

  test("a failure that applies ends the invalid state and what it awaited", () => {
    const model = applyNotification(hydrate([turn("t1", 1, [item("t1", 0)])]), resync(1), NOW);
    const [reading, generation] = issue(model);
    const failed = applyHistoryReadFailure(reading, "thread history failed at entry 7", generation);
    expect(failed.history?.failed).toBe("thread history failed at entry 7");
    expect(failed.history?.invalidatedAtGeneration).toBeUndefined();
    expect(failed.history?.awaited).toBeUndefined();
  });
});

describe("running state and the open-turn display rule", () => {
  test("an open turn shows as running only while it is the running turn", () => {
    const model = hydrate(
      [turn("t1", 1, [item("t1", 0)], "inProgress"), turn("t2", 3, [item("t2", 2)], "inProgress")],
      {
        activeTurnId: "t2",
      },
    );
    expect(model.runningTurnId).toBe("t2");
    const [t1, t2] = model.turns;
    if (!t1 || !t2) throw new Error("expected two turns");
    expect(displayTurnStatus(t1, model)).toBe("interrupted");
    expect(displayTurnStatus(t2, model)).toBe("inProgress");
    const idle = applyNotification(
      model,
      { method: "thread/status/changed", params: { threadId: THREAD_ID, ref: REF, status: { type: "idle" } } },
      NOW,
    );
    expect(idle.runningTurnId).toBeUndefined();
    expect(displayTurnStatus(t2, idle)).toBe("interrupted");
    expect(displayTurnStatus({ id: "t0", status: "completed" }, idle)).toBe("completed");
    const running = applyNotification(
      idle,
      {
        method: "thread/status/changed",
        params: { threadId: THREAD_ID, ref: REF, status: { type: "active" }, activeTurnId: "t1" },
      },
      NOW,
    );
    expect(displayTurnStatus(t1, running)).toBe("inProgress");
  });

  test("steering items come from history with their server identity", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const steer = item("t1", 1, {
      type: "steering",
      source: "user",
      text: "also check the tests",
      clientMutationId: "m1",
    });
    const next = applyNotification(model, updated([steer]), NOW);
    const shownSteer = next.turns[0]?.items[1];
    expect(shownSteer?.id).toBe(itemKey("t1", 1));
    expect(shownSteer?.clientMutationId).toBe("m1");
    expect(next.turns[0]?.items.map((i) => i.id).filter((id) => id.includes("live"))).toEqual([]);
  });

  test("a recorded model output clears a pending model retry", () => {
    const model = applyNotification(
      hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" }),
      {
        method: "evener/thread/modelRetry",
        params: {
          threadId: THREAD_ID,
          ref: REF,
          attempt: 1,
          maxAttempts: 3,
          delayMs: 1000,
          groupElapsedMs: 10,
          attemptCap: 3,
        },
      } as AnyNotification,
      NOW,
    );
    expect(model.modelRetry).toBeDefined();
    const next = applyNotification(model, updated([item("t1", 1, { roundId: "r1" })]), NOW);
    expect(next.modelRetry).toBeUndefined();
    const ignored = applyNotification(model, updated([item("t1", 1, { roundId: "r1" })], [], { epoch: -1 }), NOW);
    expect(ignored.modelRetry).toBeDefined();
  });

  test("a v6 model mints no warning item: warnings arrive as overlay notices", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const next = applyNotification(
      model,
      { method: "warning", params: { threadId: THREAD_ID, ref: REF, message: "rate limit approaching" } },
      NOW,
    );
    expect(next.turns).toBe(model.turns);
  });
});

describe("re-invalidation and reconnect", () => {
  function resync(epoch: number, bootGeneration = "1"): AnyNotification {
    return { method: "evener/thread/resync", params: { threadId: THREAD_ID, ref: REF, bootGeneration, epoch } };
  }

  test("a second resync around an in-flight read re-arms the replacement threshold", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { epoch: 0 });
    const first = applyNotification(model, resync(1), NOW);
    const [reading, generation] = issue(first);
    const second = applyNotification(reading, resync(2), NOW);
    expect(second.history?.invalidatedAtGeneration).toBe(generation);
    // Served at epoch 1, before the second resync: stale.
    const stale = applyReadResponse(
      second,
      read([turn("t1", 2, [item("t1", 1)])], { epoch: 1, requestGeneration: generation }),
      NOW,
    );
    expect(stale).toBe(second);
    const [reissued, next] = issue(stale);
    const replaced = applyReadResponse(
      reissued,
      read([turn("t1", 3, [item("t1", 2)])], { epoch: 2, requestGeneration: next }),
      NOW,
    );
    expect(replaced.history?.epoch).toBe(2);
    expect(replaced.history?.invalidatedAtGeneration).toBeUndefined();
  });

  test("a higher boot generation on an update re-arms an invalid thread", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "1" });
    const invalid = applyNotification(model, updated([item("t1", 4)], [], { bootGeneration: "2" }), NOW);
    const [reading, generation] = issue(invalid);
    const rearmed = applyNotification(reading, updated([item("t1", 5)], [], { bootGeneration: "3" }), NOW);
    expect(rearmed.history?.invalidatedAtGeneration).toBe(generation);
  });

  test("updates at the generation an invalid thread awaits do not re-arm it", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "1" });
    const invalid = applyNotification(model, updated([item("t1", 4)], [], { bootGeneration: "2" }), NOW);
    const [reading, generation] = issue(invalid);
    const same = applyNotification(reading, updated([item("t1", 5)], [], { bootGeneration: "2" }), NOW);
    const staleResync = applyNotification(same, resync(0, "1"), NOW);
    expect(staleResync.history?.invalidatedAtGeneration).toBe(invalid.history?.invalidatedAtGeneration);
    const replaced = applyReadResponse(
      staleResync,
      read([turn("t1", 6, [item("t1", 5)])], { bootGeneration: "2", requestGeneration: generation }),
      NOW,
    );
    expect(shown(replaced)).toEqual([["t1", [itemKey("t1", 5)]]]);
  });

  test("an invalid thread ignores a latest window from a lower boot generation", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "3" });
    const invalid = invalidateHistory(model);
    const [issued, generation] = issue(invalid);
    const next = applyReadResponse(issued, read([], { bootGeneration: "2", requestGeneration: generation }), NOW);
    expect(next).toBe(issued);
  });

  test("invalidateHistory makes the next latest window replace, keeping extras and deferred pages", () => {
    const base = mergeOlderItemPage(
      applyNotification(
        hydrate([turn("t2", 3, [item("t2", 2)])]),
        updated([item("t2", 4)], [], { incarnation: "inc_b" }),
        NOW,
      ),
      page([turn("t1", 1, [item("t1", 0)])], { incarnation: "inc_b" }),
    );
    const model = { ...base, extra: "kept" };
    const invalid = invalidateHistory(model);
    expect(invalid.extra).toBe("kept");
    expect(invalid.history?.deferredPages).toHaveLength(1);
    const { model: issued, requestGeneration: generation } = issueLatestWindowRead(invalid);
    expect(invalid.history?.invalidatedAtGeneration).toBe(generation - 1);
    const replaced = applyReadResponse(
      issued,
      read([turn("t5", 6, [item("t5", 5)])], { incarnation: "inc_b", requestGeneration: generation }),
      NOW,
    );
    expect(replaced.extra).toBe("kept");
    expect(shown(replaced)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t5", [itemKey("t5", 5)]],
    ]);
  });

  test("a reconnect replaces a same-snapshot history instead of merging it", () => {
    const model = hydrate([turn("t1", 2, [item("t1", 0), item("t1", 1)])]);
    const [issued, generation] = issue(invalidateHistory(model));
    const next = applyReadResponse(
      issued,
      read([turn("t1", 9, [item("t1", 8)])], { requestGeneration: generation }),
      NOW,
    );
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 8)]]]);
  });
});

describe("display edges", () => {
  test("a merge keeps the held older cursor when the earliest held item is older than the window", () => {
    // The first held turn has no item; the earliest held item is in a later turn.
    const model = mergeOlderItemPage(
      hydrate([turn("t0", 1), turn("t2", 3, [item("t2", 2)])], { olderCursor: "window" }),
      { ...page([turn("t1", 2, [item("t1", 1)])]), nextCursor: "older" },
    );
    expect(model.olderCursor).toBe("older");
    const [issued, generation] = issue(model);
    const merged = applyReadResponse(
      issued,
      read([turn("t2", 4, [item("t2", 2), item("t2", 3)])], { requestGeneration: generation, olderCursor: "window" }),
      NOW,
    );
    expect(merged.olderCursor).toBe("older");
    const [again, next] = issue(merged);
    const empty = applyReadResponse(again, read([], { requestGeneration: next }), NOW);
    expect(empty.olderCursor).toBe("older");
  });

  test("an overlay item without a turn goes to the running turn, never to a turn with no id", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)], "inProgress")], { activeTurnId: "t1" });
    const stream = streamOverlay("", "r1", 0, "hi");
    const next = applyNotification(model, upserted(stream), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0), stream.key]]]);
    const idle = hydrate([turn("t1", 1, [item("t1", 0)])]);
    const orphan = applyNotification(idle, upserted(stream), NOW);
    expect(shown(orphan)).toEqual([["t1", [itemKey("t1", 0)]]]);
  });

  test("a recorded item without a turn id is not merged into a turn with no id", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])]);
    const next = applyNotification(model, updated([item("", 4)]), NOW);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 0)]]]);
  });
});

// applyReadModel: applyReadResponse for a caller (mobile) whose own service
// layer hydrates the wire response into a ThreadModel before the merge
// boundary — every case below hydrates "fresh" directly rather than calling
// applyReadResponse with a raw response, and asserts the same outcomes the
// wire-response tests above pin.
describe("applyReadModel", () => {
  test("a model with no held history adopts the fresh read wholesale", () => {
    const { history: _held, ...bare } = hydrate([turn("t0", 1, [item("t0", 0)])]);
    const fresh = hydrate([turn("t1", 4, [item("t1", 3)])]);
    const next = applyReadModel(bare, fresh);
    expect(shown(next)).toEqual([["t1", [itemKey("t1", 3)]]]);
  });

  test("a same-incarnation read merges by version, keeping held turns the fresh read omits", () => {
    const held = hydrate([turn("t1", 1, [item("t1", 0)])]);
    const fresh = hydrate([turn("t2", 3, [item("t2", 2)])], { length: 200 });
    const next = applyReadModel(held, fresh);
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [itemKey("t2", 2)]],
    ]);
  });

  test("a shorter same-incarnation read is discarded", () => {
    const held = hydrate([turn("t1", 1, [item("t1", 0)])], { length: 200 });
    const fresh = hydrate([turn("t2", 3, [item("t2", 2)])], { length: 100 });
    const next = applyReadModel(held, fresh);
    expect(shown(next)).toEqual(shown(held));
  });

  test("another incarnation replaces the whole history", () => {
    const held = hydrate([turn("t1", 1, [item("t1", 0)])], { incarnation: "inc_a" });
    const fresh = hydrate([turn("t2", 3, [item("t2", 2)])], { incarnation: "inc_b" });
    const next = applyReadModel(held, fresh);
    expect(shown(next)).toEqual([["t2", [itemKey("t2", 2)]]]);
  });

  test("a merge keeps the held older cursor when the earliest held item is older than the fresh window", () => {
    const paged = mergeOlderItemPage(
      hydrate([turn("t0", 1), turn("t2", 3, [item("t2", 2)])], { olderCursor: "window" }),
      { ...page([turn("t1", 2, [item("t1", 1)])]), nextCursor: "older" },
    );
    expect(paged.olderCursor).toBe("older");
    const fresh = hydrate([turn("t2", 4, [item("t2", 2), item("t2", 3)])], { olderCursor: "window" });
    const next = applyReadModel(paged, fresh);
    expect(next.olderCursor).toBe("older");
    expect(shown(next)).toEqual([
      ["t0", []],
      ["t1", [itemKey("t1", 1)]],
      ["t2", [itemKey("t2", 2), itemKey("t2", 3)]],
    ]);
  });

  // roborev round 1 (High): a caller here (mobile) never issues a request
  // generation of its own — no issueLatestWindowRead, no requestGeneration
  // on the wire request — so every read hydrates at appliedGeneration 0.
  // readDisposition's own invalidation gate (`generation <=
  // invalidatedAtGeneration`) assumes a caller that bumps its OWN generation
  // before every read; gating on it here would read every recovering read's
  // generation (0) as no newer than what invalidated it (0), discard it
  // forever, and freeze the thread.
  test("a resync-invalidated model recovers on the next read despite carrying no request generation of its own", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "1", epoch: 0 });
    const invalid = applyNotification(
      model,
      { method: "evener/thread/resync", params: { threadId: THREAD_ID, ref: REF, bootGeneration: "1", epoch: 1 } },
      NOW,
    );
    expect(invalid.history?.invalidatedAtGeneration).toBeDefined();
    const fresh = hydrate([turn("t1", 2, [item("t1", 1)])], { bootGeneration: "1", epoch: 1 });
    const recovered = applyReadModel(invalid, fresh);
    expect(recovered.history?.invalidatedAtGeneration).toBeUndefined();
    expect(shown(recovered)).toEqual([["t1", [itemKey("t1", 1)]]]);
  });

  // roborev round 1 (Medium): a fresh read with no snapshot of its own must
  // not blank a held real identity — the next genuinely versioned read would
  // then read a real incarnation against an emptied one and replace
  // wholesale, discarding the very history this merge just preserved.
  test("a fresh read with no snapshot identity keeps the held identity, not an empty one", () => {
    const held = hydrate([turn("t1", 1, [item("t1", 0)])], {
      bootGeneration: "1",
      epoch: 1,
      incarnation: "inc_a",
      length: 50,
    });
    const { history: _legacyHistory, ...legacyFresh } = hydrate([turn("t1", 2, [item("t1", 1)])]);
    const merged = applyReadModel(held, legacyFresh);
    expect(merged.history?.bootGeneration).toBe("1");
    expect(merged.history?.incarnation).toBe("inc_a");
    // A later genuinely versioned read at the SAME identity still merges —
    // the blanked-identity bug would have read this as a new incarnation
    // and replaced, dropping t1.
    const laterReal = hydrate([turn("t2", 3, [item("t2", 2)])], {
      bootGeneration: "1",
      epoch: 1,
      incarnation: "inc_a",
      length: 60,
    });
    const next = applyReadModel(merged, laterReal);
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0), itemKey("t1", 1)]],
      ["t2", [itemKey("t2", 2)]],
    ]);
  });
});

describe("serving-fact replacement contract", () => {
  test("legacy failed-live reads retain their known erase cost and deferred pages retain the frozen envelope", () => {
    const model = hydrate([turn("t1", 1, [item("t1", 0)]), turn("t2", 3, [item("t2", 2)])], { bootGeneration: "42" });
    const [issued, generation] = issue(model);
    const legacyRead = read([turn("t2", 3, [item("t2", 2)])], {
      bootGeneration: "daemonless",
      authoritative: true,
      requestGeneration: generation,
    });
    const replaced = applyReadResponse(issued, legacyRead, NOW);
    expect(shown(replaced)).toEqual([["t2", [itemKey("t2", 2)]]]);
    expect(replaced.history?.bootGeneration).toBe("daemonless");
    expect(replaced.servingFacts).toBeUndefined();

    const invalid = applyNotification(model, updated([], [], { bootGeneration: "42", incarnation: "next" }), NOW);
    const legacyPage = page([turn("t1", 1, [item("t1", 0)])], {
      bootGeneration: "42",
      incarnation: "next",
      authoritative: true,
    });
    const state = currentTranscriptState(mergeOlderItemPage(invalid, legacyPage));
    expect(state?.history.deferredPages).toHaveLength(1);
    const legacyKeys = ["data", "nextCursor", "bootGeneration", "epoch", "snapshot", "authoritative"];
    expect(Object.keys(legacyPage).every((key) => legacyKeys.includes(key))).toBe(true);
    const decoded = decodeCurrentTranscriptState(JSON.parse(JSON.stringify(state)));
    expect(decoded?.history.deferredPages[0]).toEqual(legacyPage);
  });

  test.each([
    { servedFrom: "live-daemon", fallbackReason: undefined, bootGeneration: "1", keep: false },
    { servedFrom: "saved-index", fallbackReason: undefined, bootGeneration: "daemonless", keep: false },
    { servedFrom: "saved-index", fallbackReason: "live-read-empty", bootGeneration: "1", keep: true },
    { servedFrom: "saved-index", fallbackReason: "live-read-failed", bootGeneration: "daemonless", keep: true },
  ])("$servedFrom $fallbackReason preserves only the intended history", (facts) => {
    const model = hydrate([turn("t1", 3, [item("t1", 0), item("t1", 1), item("t1", 2)])], {
      bootGeneration: facts.fallbackReason ? "1" : facts.bootGeneration,
    });
    const [issued, generation] = issue(model);
    const response = Object.assign(
      read([turn("t1", 3, [item("t1", 0), item("t1", 2)])], {
        bootGeneration: facts.bootGeneration,
        requestGeneration: generation,
        authoritative: false,
      }),
      { servedFrom: facts.servedFrom, fallbackReason: facts.fallbackReason, asOf: "2026-11-08T01:02:03Z" },
    );
    const next = applyReadResponse(issued, response, NOW);
    expect(shown(next)).toEqual([
      [
        "t1",
        facts.keep ? [itemKey("t1", 0), itemKey("t1", 1), itemKey("t1", 2)] : [itemKey("t1", 0), itemKey("t1", 2)],
      ],
    ]);
    if (facts.keep) expect(next.history?.bootGeneration).toBe(model.history?.bootGeneration);
    const hydrated = applyReadModel(model, hydrateThread(response, REF, NOW));
    expect(shown(hydrated)).toEqual(shown(next));
  });

  test("a failed-live saved page retains the held live identity", () => {
    const model = hydrate([turn("t2", 3, [item("t2", 2)])]);
    const response = Object.assign(
      page([turn("t1", 1, [item("t1", 0)])], { bootGeneration: "daemonless", authoritative: false }),
      {
        servedFrom: "saved-index",
        fallbackReason: "live-read-failed",
        asOf: "2026-11-08T01:02:03Z",
      },
    );
    const next = mergeOlderItemPage(model, response);
    expect(shown(next)).toEqual([
      ["t1", [itemKey("t1", 0)]],
      ["t2", [itemKey("t2", 2)]],
    ]);
    expect(next.history?.bootGeneration).toBe(model.history?.bootGeneration);
    expect(next.history?.invalidatedAtGeneration).toBeUndefined();
  });

  test("versioned deferred pages reload with facts and reject malformed provenance", () => {
    const model = applyNotification(
      hydrate([turn("t2", 3, [item("t2", 2)])]),
      updated([], [], { incarnation: "next" }),
      NOW,
    );
    const response = Object.assign(page([turn("t1", 1, [item("t1", 0)])], { incarnation: "next" }), {
      servedFrom: "live-daemon",
      asOf: "2026-11-08T01:02:03Z",
      instanceId: "instance-A",
      latestExecutionTurnId: "t2",
    });
    const deferred = mergeOlderItemPage(model, response);
    const state = currentTranscriptState(deferred);
    expect(state?.history.deferredPages).toHaveLength(1);
    const decoded = decodeCurrentTranscriptState(JSON.parse(JSON.stringify(state)));
    expect(decoded?.history.deferredPages[0]).toMatchObject({
      servedFrom: "live-daemon",
      instanceId: "instance-A",
      latestExecutionTurnId: "t2",
    });
    const broken = JSON.parse(JSON.stringify(state));
    broken.history.deferredPages[0].fallbackReason = "live-read-failed";
    expect(decodeCurrentTranscriptState(broken)).toBeUndefined();
    const unknownFact = JSON.parse(JSON.stringify(state));
    unknownFact.fields.servingFacts = { servedFrom: "saved-index", asOf: "2026-11-08T01:02:03Z", unexpectedFact: true };
    expect(decodeCurrentTranscriptState(unknownFact)).toBeUndefined();
  });
});

describe("notifications delivered before an answer that is older than them", () => {
  const target = { ref: REF, threadId: THREAD_ID };
  const recorded = (length: number, over: Snapshot = {}): AnyNotification => ({
    method: "history/updated",
    params: {
      ...target,
      bootGeneration: over.bootGeneration ?? "1",
      epoch: over.epoch ?? 0,
      snapshot: { incarnation: over.incarnation ?? "inc_a", length },
      items: [item("turn_a", length - 1)],
    },
  });
  const upserted = (key: string, text: string): AnyNotification => ({
    method: "overlay/upserted",
    params: {
      ...target,
      item: { key, turnId: "turn_a", anchor: { entry: 200, item: 0 }, kind: "stream", streamId: key, item: { text } },
    } as never,
  });
  const delta = (key: string, text: string): AnyNotification => ({
    method: "overlay/delta",
    params: { ...target, key, field: "text", delta: text } as never,
  });
  const status = (type: string): AnyNotification => ({
    method: "thread/status/changed",
    params: { ...target, status: { type } } as never,
  });
  const held = () => hydrateThread(read([turn("turn_a", 1)], { length: 100 }), REF, NOW);

  test("an answer that contains every recorded update takes nothing from before it", () => {
    expect(notificationsPastRead(held(), [status("active"), recorded(99), recorded(100), upserted("s", "a")])).toEqual(
      [],
    );
    expect(notificationsPastRead({ ...held(), history: undefined }, [recorded(101)])).toEqual([]);
  });

  test.each([{ bootGeneration: "2" }, { epoch: 1 }, { incarnation: "inc_b" }])(
    "the length of another record proves nothing: %o",
    (identity) => {
      expect(notificationsPastRead(held(), [status("active"), recorded(101, identity)])).toEqual([]);
    },
  );

  test("a later update keeps all but the updates and the text the answer can already hold", () => {
    const first = status("active");
    const opened = upserted("own", "a");
    const own = delta("own", "b");
    const later = [recorded(102), delta("answered", "d"), status("idle")];
    expect(
      notificationsPastRead(held(), [first, recorded(100), delta("answered", "c"), opened, own, ...later]),
    ).toEqual([first, opened, own, ...later]);
  });

  test("replaying them twice changes nothing", () => {
    const model = held();
    const frames = notificationsPastRead(model, [recorded(101), recorded(103)]);
    const replay = (from: ThreadModel) => frames.reduce((next, frame) => applyNotification(next, frame, NOW), from);
    const once = replay(model);
    expect(once.history?.length).toBe(103);
    expect(once.turns.flatMap((each) => each.items.map((each) => each.version))).toEqual([101, 103]);
    expect(replay(once)).toEqual(once);
  });
});
