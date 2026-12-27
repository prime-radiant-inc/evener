import { expect, test } from "vitest";
import { decodeHistoryServingResponse, type HistoryServingFacts } from "./historyServing";
import type { ItemModel, ThreadModel, TurnModel } from "./model";
import { applyNotification } from "./reducer";
import { itemAt, turnAt } from "./testing/modelAccessors";
import {
  applyHistory,
  CAPABILITIES,
  hydrateWithShaImage,
  positionedFragmentTurn,
  quotaRetry,
  SHA_IMAGE,
  type TestThreadOverrides,
  testEscalation,
  testHydrate,
  testHydrateV6,
  testThread,
} from "./testing/reducerTestKit";
import { currentTranscriptState, decodeCurrentTranscriptState } from "./transcriptCache";
import {
  applyHistoryReadFailure,
  applyReadModel,
  applyReadResponse,
  collectAuthoritativeMutationIds,
  displayTurnSources,
  frontierFromCursor,
  hydrateThread,
  issueLatestWindowRead,
  mergeHistory,
  mergeOlderItemPage,
  mergeSavedViewPage,
  mergeTranscriptItemVersioned,
  mergeTranscriptTurnVersioned,
  olderFrontierOf,
  pruneBackgroundHistoryBodies,
  splitWireTurns,
  withDisplay,
  withoutEphemeralFlushRows,
} from "./transcriptHistory";
import { itemIsIdentityOnly, markItemIdentityOnly, markItemTextOmitted } from "./transcriptItems";
import type {
  OverlayItem,
  Thread,
  ThreadHistoryTurnsListResponse,
  ThreadItem,
  ThreadReadResponse,
  Turn,
} from "./types.gen";

// A v6 read response for the standard test thread. `olderCursor` absent is a
// source read that named no older history; a value is the opaque continuation.
function historyRead(olderCursor?: string): ThreadReadResponse {
  return {
    thread: testThread(),
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    ...(olderCursor === undefined ? {} : { olderCursor }),
  } as ThreadReadResponse;
}

function normalHistoryPage(length: number, data: Turn[]): ThreadHistoryTurnsListResponse {
  return {
    data,
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length },
    servedFrom: "live-daemon",
    instanceId: "daemon",
    asOf: "2026-11-08T00:00:00Z",
    nextCursor: "older-page",
  };
}

function pageOrderingModel(): ThreadModel {
  return hydrateThread(
    {
      ...historyRead("latest-cursor"),
      thread: testThread({ turns: [positionedFragmentTurn("latest", [["latest", 90]])] }),
      snapshot: { incarnation: "inc-1", length: 100 },
    },
    "ref_t",
    1000,
  );
}

test("reverse-order normal pages retain a newer tool result without advancing latest completeness", () => {
  const toolTurn = (version: number): Turn => ({
    id: "tool-turn",
    status: "completed",
    version,
    itemsView: "fragment",
    items: [
      {
        id: "tool",
        turnId: "tool-turn",
        type: "commandExecution",
        callId: "call",
        status: "completed",
        output: `output-${version}`,
        version,
        position: { entry: 10, item: 0 },
      },
    ],
  });
  const held = mergeOlderItemPage(pageOrderingModel(), normalHistoryPage(120, [toolTurn(120)]));
  expect(held.history?.length).toBe(100);
  expect(held.turns.flatMap((turn) => turn.items).find((item) => item.id === "tool")).toMatchObject({
    version: 120,
    output: "output-120",
  });
  const late = mergeOlderItemPage(held, normalHistoryPage(110, [toolTurn(110)]));
  expect(late.history?.length).toBe(100);
  expect(late.turns.flatMap((turn) => turn.items).find((item) => item.id === "tool")).toMatchObject({
    version: 120,
    output: "output-120",
  });
});

test("an older overlapping page cannot resurrect an omission made by a newer normal page", () => {
  const oldTurn = positionedFragmentTurn("paged", [
    ["left", 10],
    ["omitted", 15],
    ["right", 20],
  ]);
  const newerTurn = positionedFragmentTurn("paged", [
    ["left", 10],
    ["right", 20],
  ]);
  const seeded = mergeOlderItemPage(pageOrderingModel(), normalHistoryPage(110, [oldTurn]));
  expect(seeded.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("omitted");
  const replaced = mergeOlderItemPage(seeded, normalHistoryPage(120, [newerTurn]));
  expect(replaced.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
  const late = mergeOlderItemPage(replaced, normalHistoryPage(110, [oldTurn]));
  expect(late.history?.length).toBe(100);
  expect(late.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
});

test("a lower-snapshot disjoint normal page remains usable after a newer page", () => {
  const newer = mergeOlderItemPage(
    pageOrderingModel(),
    normalHistoryPage(120, [positionedFragmentTurn("first-page", [["first", 10]])]),
  );
  const disjoint = mergeOlderItemPage(
    newer,
    normalHistoryPage(110, [positionedFragmentTurn("second-page", [["second", 30]])]),
  );
  expect(disjoint.history?.length).toBe(100);
  expect(disjoint.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["first", "second", "latest"]);
});

// Item versions are entry ordinals; a response's snapshot length is transcript
// bytes. A bounded read therefore states its own omission boundary with the
// highest entry ordinal it returned, never with that byte count.
function versionedFragmentTurn(entries: number[]): Turn {
  const turn = positionedFragmentTurn(
    "paged",
    entries.map((entry) => [`entry-${entry}`, entry] as const),
  );
  return { ...turn, items: (turn.items ?? []).map((item) => ({ ...item, version: item.position?.entry })) };
}

function boundedTailRead(length: number, entries: number[]) {
  return {
    ...historyRead("read-cursor"),
    thread: testThread({ turns: [versionedFragmentTurn(entries)] }),
    snapshot: { incarnation: "inc-1", length },
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
  };
}

test("a bounded read preserves a held item recorded after the entries it returned", () => {
  const held = mergeOlderItemPage(
    pageOrderingModel(),
    normalHistoryPage(100, [versionedFragmentTurn([5, 6, 7, 8, 12])]),
  );
  const next = applyReadResponse(held, boundedTailRead(4_000, [5, 7, 8]), 1001);
  const ids = next.turns.flatMap((turn) => turn.items).map((item) => item.id);
  expect(ids).toContain("entry-12");
  // The control: entry 6 is inside the entries the read covered and was not
  // returned, so it is a genuine omission and must stay removed.
  expect(ids).not.toContain("entry-6");
});

// A saved fallback window speaks for the saved index, not for the live
// continuation. When the held model still names a live cursor, a fallback that
// reaches further back must not replace it with its own exhausted frontier.
test("a disjoint fallback window keeps the held live continuation", () => {
  const live = hydrateThread(
    {
      ...historyRead("before-5"),
      thread: testThread({ turns: [versionedFragmentTurn([5, 6])] }),
      snapshot: { incarnation: "inc-1", length: 100 },
    },
    "ref_t",
    1000,
  );
  expect(live.olderCursor).toBe("before-5");
  const fallback = {
    ...historyRead(undefined),
    thread: testThread({ turns: [versionedFragmentTurn([1])] }),
    snapshot: { incarnation: "inc-1", length: 100 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:00Z",
  };
  const next = applyReadModel(live, hydrateThread(fallback, "ref_t", 1001));
  expect(next.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["entry-1", "entry-5", "entry-6"]);
  expect(next.olderCursor).toBe("before-5");
  expect(olderFrontierOf(next)).toBe("before-5");
});

for (const facts of ["legacy", "unavailable"] as const) {
  for (const authoritative of [false, true]) {
    test(`${facts} read preserves its existing authoritative policy: ${authoritative}`, () => {
      const turn = (version: number): Turn => {
        const value = positionedFragmentTurn("paged", [["value", 10]], { version });
        return { ...value, items: value.items?.map((item) => ({ ...item, version })) };
      };
      const held = mergeOlderItemPage(pageOrderingModel(), normalHistoryPage(120, [turn(120)]));
      expect(held.turns.flatMap((value) => value.items).find((item) => item.id === "value")?.version).toBe(120);
      const read = {
        ...historyRead("read-cursor"),
        thread: testThread({ turns: [turn(110)] }),
        snapshot: { incarnation: "inc-1", length: 110 },
        authoritative,
        ...(facts === "unavailable" ? { servingFactsUnavailableReason: "method-unavailable" } : {}),
      };
      const next = applyReadResponse(held, read, 1001);
      expect(next.history?.length).toBe(110);
      expect(next.turns.flatMap((value) => value.items).find((item) => item.id === "value")?.version).toBe(
        authoritative ? 110 : 120,
      );
    });
  }
}

// A notification can be projected after the page that omitted one of its
// identities. The newer page's observation still wins: a recorded notification
// cannot put an omitted identity back.
test("a saved page cannot resurrect a newer page omission", () => {
  const replaced = mergeOlderItemPage(
    mergeOlderItemPage(
      pageOrderingModel(),
      normalHistoryPage(110, [
        positionedFragmentTurn("paged", [
          ["left", 10],
          ["omitted", 15],
          ["right", 20],
        ]),
      ]),
    ),
    normalHistoryPage(120, [
      positionedFragmentTurn("paged", [
        ["left", 10],
        ["right", 20],
      ]),
    ]),
  );
  expect(replaced.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
  const saved = mergeSavedViewPage(replaced, {
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 110 },
    data: [
      positionedFragmentTurn("paged", [
        ["left", 10],
        ["omitted", 15],
        ["right", 20],
      ]),
    ],
    nextCursor: "saved-page",
  } as ThreadHistoryTurnsListResponse);
  expect(saved.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
});

test("a delayed recorded notification cannot resurrect a newer page omission", () => {
  const replaced = mergeOlderItemPage(
    mergeOlderItemPage(
      pageOrderingModel(),
      normalHistoryPage(110, [
        positionedFragmentTurn("paged", [
          ["left", 10],
          ["omitted", 15],
          ["right", 20],
        ]),
      ]),
    ),
    normalHistoryPage(120, [
      positionedFragmentTurn("paged", [
        ["left", 10],
        ["right", 20],
      ]),
    ]),
  );
  expect(replaced.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
  const updated = applyNotification(
    replaced,
    {
      method: "history/updated",
      params: {
        ref: "ref_t",
        threadId: "thr_t",
        bootGeneration: "",
        epoch: 1,
        snapshot: { incarnation: "inc-1", length: 110 },
        items: [
          {
            id: "omitted",
            turnId: "paged",
            type: "agentMessage",
            text: "omitted",
            position: { entry: 15, item: 0 },
            version: 15,
          },
        ],
      },
    },
    1002,
  );
  expect(updated.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
});

// A delayed fallback carries whatever the saved index held when the live read
// failed, including an item a newer live page has since omitted. The newer
// page's observation still wins; the fallback cannot resurrect it.
for (const entryPoint of ["response", "model"] as const) {
  test(`${entryPoint} fallback containing an omitted key cannot resurrect it`, () => {
    const omittedPage = normalHistoryPage(110, [
      positionedFragmentTurn("paged", [
        ["left", 10],
        ["omitted", 15],
        ["right", 20],
      ]),
    ]);
    const replaced = mergeOlderItemPage(
      mergeOlderItemPage(pageOrderingModel(), omittedPage),
      normalHistoryPage(120, [
        positionedFragmentTurn("paged", [
          ["left", 10],
          ["right", 20],
        ]),
      ]),
    );
    expect(replaced.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
    const read = {
      ...historyRead("read-cursor"),
      thread: testThread({
        turns: [
          positionedFragmentTurn("paged", [
            ["left", 10],
            ["omitted", 15],
            ["right", 20],
          ]),
        ],
      }),
      snapshot: { incarnation: "inc-1", length: 110 },
      servedFrom: "saved-index",
      fallbackReason: "live-read-failed",
      asOf: "2026-11-08T00:00:00Z",
    };
    const next =
      entryPoint === "response"
        ? applyReadResponse(replaced, read, 1001)
        : applyReadModel(replaced, hydrateThread(read, "ref_t", 1001));
    expect(next.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
  });
}

for (const entryPoint of ["response", "model"] as const) {
  for (const fallback of [false, true]) {
    test(`${entryPoint} ${fallback ? "fallback" : "normal"} reads retain newer page omissions`, () => {
      const oldPage = normalHistoryPage(110, [
        positionedFragmentTurn("paged", [
          ["left", 10],
          ["omitted", 15],
          ["right", 20],
        ]),
      ]);
      const replaced = mergeOlderItemPage(
        mergeOlderItemPage(pageOrderingModel(), oldPage),
        normalHistoryPage(120, [
          positionedFragmentTurn("paged", [
            ["left", 10],
            ["right", 20],
          ]),
        ]),
      );
      const read = {
        ...historyRead("read-cursor"),
        thread: testThread({ turns: [positionedFragmentTurn("latest", [["latest", 90]])] }),
        snapshot: { incarnation: "inc-1", length: 110 },
        servedFrom: fallback ? "saved-index" : "live-daemon",
        ...(fallback ? { fallbackReason: "live-read-failed" } : {}),
        asOf: "2026-11-08T00:00:00Z",
      };
      const refreshed =
        entryPoint === "response"
          ? applyReadResponse(replaced, read, 1001)
          : applyReadModel(replaced, hydrateThread(read, "ref_t", 1001));
      expect(refreshed.history?.length).toBe(fallback ? 100 : 110);
      const late = mergeOlderItemPage(refreshed, oldPage);
      expect(late.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
    });
  }

  test(`${entryPoint} normal read cannot undo a newer overlapping page observation`, () => {
    const newer = mergeOlderItemPage(
      pageOrderingModel(),
      normalHistoryPage(120, [
        positionedFragmentTurn("paged", [
          ["left", 10],
          ["right", 20],
        ]),
      ]),
    );
    const read = {
      ...historyRead("read-cursor"),
      thread: testThread({
        turns: [
          positionedFragmentTurn("paged", [
            ["left", 10],
            ["omitted", 15],
            ["right", 20],
          ]),
        ],
      }),
      snapshot: { incarnation: "inc-1", length: 110 },
      servedFrom: "live-daemon",
      asOf: "2026-11-08T00:00:00Z",
    };
    const refreshed =
      entryPoint === "response"
        ? applyReadResponse(newer, read, 1001)
        : applyReadModel(newer, hydrateThread(read, "ref_t", 1001));
    expect(refreshed.history?.length).toBe(110);
    expect(refreshed.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("omitted");
  });
}

for (const recovery of ["invalidated", "failed"] as const) {
  test(`accepted saved fallback recovers ${recovery} history and resumes live notifications`, () => {
    const latest = positionedFragmentTurn("turn_latest", [["held-newer", 9]], { version: 9 });
    const read = {
      ...historyRead("latest-cursor"),
      thread: testThread({ turns: [latest] }),
      snapshot: { incarnation: "inc-1", length: 9 },
      servedFrom: "live-daemon",
      asOf: "2026-11-08T00:00:00Z",
    };
    let held = hydrateThread(read, "ref_t", 1000);
    held = mergeOlderItemPage(held, {
      data: [positionedFragmentTurn("turn_older", [["held-older", 1]])],
      bootGeneration: "",
      epoch: 1,
      snapshot: read.snapshot,
      nextCursor: "held-older-cursor",
    });
    const originalIdentity = held.history;
    const inFlight = issueLatestWindowRead(held);
    held = applyNotification(
      inFlight.model,
      {
        method: "history/updated",
        params: {
          threadId: "thr_t",
          ref: "ref_t",
          bootGeneration: "",
          epoch: 1,
          snapshot: { incarnation: "inc-pending", length: 10 },
          items: [],
        },
      },
      1001,
    );
    expect(held.history).toMatchObject({
      invalidatedAtGeneration: inFlight.requestGeneration,
      awaited: { bootGeneration: "", epoch: 1 },
      pendingIncarnation: "inc-pending",
    });
    if (recovery === "failed") {
      const failing = issueLatestWindowRead(held);
      held = applyHistoryReadFailure(failing.model, "HISTORY_FAILURE_SENTINEL", failing.requestGeneration);
      expect(held.history?.failed).toBeDefined();
    }
    const issued = issueLatestWindowRead(held);
    const fallback = {
      ...historyRead(),
      thread: testThread({ turns: [positionedFragmentTurn("turn_latest", [["saved-only", 8]])] }),
      bootGeneration: "",
      epoch: 0,
      snapshot: { incarnation: "saved-inc", length: 8 },
      servedFrom: "saved-index",
      fallbackReason: "live-read-failed",
      asOf: "2026-11-08T00:00:01Z",
    };
    expect(applyReadResponse(issued.model, { ...fallback, requestGeneration: inFlight.requestGeneration }, 1002)).toBe(
      issued.model,
    );
    let recovered = applyReadResponse(issued.model, { ...fallback, requestGeneration: issued.requestGeneration }, 1003);
    expect(recovered.history?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual([
      "held-older",
      "saved-only",
      "held-newer",
    ]);
    expect(recovered.olderCursor).toBe("held-older-cursor");
    expect(recovered.olderFrontier).toBe("held-older-cursor");
    expect(recovered.history).toMatchObject({
      bootGeneration: originalIdentity?.bootGeneration,
      epoch: originalIdentity?.epoch,
      incarnation: originalIdentity?.incarnation,
      length: originalIdentity?.length,
      appliedGeneration: issued.requestGeneration,
      issuedGeneration: issued.requestGeneration,
    });
    recovered = applyHistory(
      recovered,
      {
        snapshot: { incarnation: "inc-1", length: 10 },
        items: [{ id: "live-recorded", turnId: "turn_latest", type: "agentMessage", version: 10 }],
      },
      1004,
    );
    expect(recovered.history?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toContain("live-recorded");
    const overlay: OverlayItem = {
      key: "stream:recovered",
      kind: "stream",
      turnId: "turn_latest",
      item: { id: "live-overlay", turnId: "turn_latest", type: "agentMessage", text: "OVERLAY_" },
    };
    recovered = applyNotification(
      recovered,
      { method: "overlay/upserted", params: { threadId: "thr_t", ref: "ref_t", item: overlay } },
      1005,
    );
    recovered = applyNotification(
      recovered,
      {
        method: "overlay/delta",
        params: { threadId: "thr_t", ref: "ref_t", key: overlay.key, field: "text", delta: "DELTA" },
      },
      1006,
    );
    expect(recovered.turns.flatMap((turn) => turn.items).find((item) => item.id === "live-overlay")?.text).toBe(
      "OVERLAY_DELTA",
    );
    for (const field of ["invalidatedAtGeneration", "awaited", "pendingIncarnation", "failed"]) {
      expect(recovered.history).not.toHaveProperty(field);
    }
  });
}

test("hydration omits unavailable serving facts from the model shape", () => {
  for (const response of [historyRead(), { thread: testThread() }]) {
    expect(hydrateThread(response, "ref_t", 1000)).not.toHaveProperty("servingFacts");
  }
});

for (const path of ["wire", "hydrated"] as const) {
  test(`${path} refresh clears previous serving facts when the new read has none`, () => {
    const live = { ...historyRead(), servedFrom: "live-daemon", asOf: "2026-11-08T00:00:00Z" };
    const held = hydrateThread(live, "ref_t", 1000);
    expect(held.servingFacts?.servedFrom).toBe("live-daemon");
    const response = { ...historyRead(), epoch: 2, requestGeneration: 1 };
    const refreshed =
      path === "wire"
        ? applyReadResponse(held, response, 1001)
        : applyReadModel(held, hydrateThread(response, "ref_t", 1001));
    expect(refreshed).not.toHaveProperty("servingFacts");
    expect(held.servingFacts?.servedFrom).toBe("live-daemon");
  });
}

// The daemon was killed while the second call ran, so history still holds it open.
function cutOffRead(status: string, facts: HistoryServingFacts = {}, epoch = 1): ThreadReadResponse {
  const call = (id: string, status: string, entry: number) => ({
    id,
    turnId: "turn_1",
    type: "commandExecution",
    toolName: "shell",
    callId: id,
    status,
    version: entry,
    transcriptKey: `entry:${entry}`,
    position: { entry, item: 0 },
  });
  return {
    ...historyRead(),
    epoch,
    requestGeneration: epoch,
    thread: testThread({
      status: { type: status },
      turns: [
        {
          id: "turn_1",
          status: "inProgress",
          version: 1,
          itemsView: "full",
          items: [call("call_done", "completed", 1), call("call_cut", "inProgress", 2)],
        },
      ] as Turn[],
    }),
    ...facts,
  } as ThreadReadResponse;
}

const callStatuses = (turns: readonly TurnModel[] | undefined) =>
  Object.fromEntries((turns ?? []).flatMap((turn) => turn.items.map((item) => [item.id, item.status])));
const RECORDED = { call_done: "completed", call_cut: "inProgress" };

for (const entryPoint of ["a fresh client", "an open client"] as const) {
  test(`${entryPoint} reads a call as interrupted once no daemon can finish it`, () => {
    const cold = cutOffRead("notLoaded", { servedFrom: "saved-index", asOf: "2026-11-08T00:00:00Z" }, 2);
    const running = hydrateThread(cutOffRead("active"), "ref_t", 1000);
    expect(callStatuses(running.turns)).toEqual(RECORDED);
    const model =
      entryPoint === "a fresh client" ? hydrateThread(cold, "ref_t", 1000) : applyReadResponse(running, cold, 1001);

    expect(callStatuses(model.turns)).toEqual({ call_done: "completed", call_cut: "interrupted" });
    // Only the display settles: history keeps what was recorded, and a daemon
    // that comes back shows the call as its own records have it.
    expect(callStatuses(model.history?.turns)).toEqual(RECORDED);
    expect(callStatuses(applyReadResponse(model, cutOffRead("active", {}, 3), 1002).turns)).toEqual(RECORDED);
  });
}

test("a saved read that stands in for an unanswered daemon leaves its running call open", () => {
  const facts = { servedFrom: "saved-index", fallbackReason: "live-read-failed", asOf: "2026-11-08T00:00:00Z" };
  expect(callStatuses(hydrateThread(cutOffRead("notLoaded", facts), "ref_t", 1000).turns)).toEqual(RECORDED);
});

const WAITING = {
  queue: { revision: 4, depth: 1, texts: ["later"], ids: ["queue_1"], clientMutationIds: ["m-later"] },
  pendingMutations: [
    {
      clientMutationId: "m-later",
      method: "turn/queue",
      executionState: "accepted",
      projectionState: "pending",
      queueEntryIds: ["queue_1"],
      input: [{ type: "text", text: "later" }],
    },
  ],
};
// A saved read that cannot tell what waits: its queue is empty for want of an answer.
const NO_ANSWER = { queue: { revision: 0 }, waitingInputUnknown: true };

for (const path of ["wire", "hydrated"] as const) {
  const reread = (held: ThreadModel, evener: Partial<Thread["evener"]>, thread: Partial<Thread> = {}, at = 1) => {
    const response = { ...historyRead(), requestGeneration: at, thread: testThread({ ...thread, evener }) };
    return path === "wire"
      ? applyReadResponse(held, response, 1000 + at)
      : applyReadModel(held, hydrateThread(response, "ref_t", 1000 + at));
  };
  const waiting = () => hydrateThread({ ...historyRead(), thread: testThread({ evener: WAITING }) }, "ref_t", 1000);

  test(`${path} read that cannot tell what waits leaves the waiting input as it was`, () => {
    const held = reread(waiting(), NO_ANSWER);
    expect(held).toMatchObject(WAITING);
    // However often that happens, the next read that can tell decides.
    const answered = reread(reread(held, NO_ANSWER, {}, 2), { queue: { revision: 5 } }, {}, 3);
    expect(answered.queue).toEqual({ revision: 5 });
    expect(answered.pendingMutations).toEqual([]);
  });

  test(`${path} read of another thread takes over no waiting input`, () => {
    const replaced = reread(waiting(), NO_ANSWER, { id: "thread_other" });
    expect(replaced.queue).toEqual({ revision: 0 });
    expect(replaced.pendingMutations).toEqual([]);
  });
}

test("hydrateThread records a real read's older-frontier provenance (#5585)", () => {
  const cursorless = hydrateThread(historyRead(), "ref_t", 1000);
  expect(cursorless.olderCursor).toBeUndefined();
  // A source read with no cursor names the end of older history; it is not
  // the same state as a cache seed that never asked.
  expect(cursorless.olderFrontier).toBe("none");

  const windowed = hydrateThread(historyRead("cursor-1"), "ref_t", 1000);
  expect(windowed.olderCursor).toBe("cursor-1");
  expect(windowed.olderFrontier).toBe("cursor-1");
});

test("a model that never recorded a frontier is unknown, never source-named none (#5585)", () => {
  expect(olderFrontierOf({})).toBe("unknown");
  expect(olderFrontierOf({ olderFrontier: "none" })).toBe("none");
  expect(frontierFromCursor({})).toBe("none");
  expect(frontierFromCursor({ olderCursor: "c9" })).toBe("c9");
});

test("bounds identity reads on hydration and replay", () => {
  const n = 32;
  const turn = versionedFragmentTurn(Array.from({ length: n }, (_, i) => i + 1));
  const fragment = splitWireTurns([{ ...turn, version: n }], undefined);
  let reads = 0;
  for (const item of fragment.items) {
    Object.defineProperty(item, "transcriptKey", {
      get: () => {
        reads++;
        return item.id;
      },
    });
  }
  const held = mergeHistory([], fragment);
  const freshReads = reads;
  reads = 0;
  const replay = mergeHistory(held, fragment);
  expect(held[0]?.items).toHaveLength(n);
  expect(replay).toBe(held);
  expect.soft(freshReads).toBeLessThanOrEqual(4 * n);
  expect.soft(reads).toBeLessThanOrEqual(4 * n);

  reads = 0;
  const firstOnly = mergeHistory(held, { turns: [], items: fragment.items.slice(0, 1) });
  expect(firstOnly).toBe(held);
  expect(reads).toBeLessThanOrEqual(2);
});

test("updates the first matching row in each turn without reordering it across inserts", () => {
  const row = (id: string, entry?: number): ItemModel => ({
    id,
    turnId: "a",
    type: "assistant",
    text: "",
    version: 1,
    position: entry === undefined ? undefined : { entry, item: 0 },
  });
  const first = { ...row("original", 4), transcriptKey: "shared" };
  const duplicate = { ...first, id: "duplicate" };
  const held = [{ id: "a", status: "completed", items: [first, duplicate] }];
  const items = [
    row("tail"),
    row("early", 2),
    { ...row("shared", 1), turnId: "b" },
    row("tie", 2),
    { ...row("shared", 12), version: 2 },
    row("shared", 10),
    row("middle", 6),
    row("last"),
    { ...row("early", 2), version: 2 },
  ];
  const merged = mergeHistory(held, { turns: [], items });
  expect(merged.map((turn) => turn.items.map((item) => item.id))).toEqual([
    ["shared"],
    ["early", "tie", "middle", "shared", "duplicate", "tail", "last"],
  ]);
  expect(merged[1]?.items[0]?.version).toBe(2);
  expect(merged[1]?.items[3]?.position?.entry).toBe(12);
  expect(merged[1]?.items[4]).toBe(duplicate);
  const early = row("early", 2);
  const updated = { ...early, version: 2 };
  const tie = row("tie", 2);
  const inserted = mergeHistory(held, { turns: [], items: [early, tie, updated] });
  expect(inserted[0]?.items).toEqual([updated, tie, first, duplicate]);
  expect(held[0]?.items).toEqual([first, duplicate]);
});

test("held-only updates fill a placeholder and its evidence without adding rows", () => {
  const body: ItemModel = { id: "i", turnId: "a", type: "assistant", text: "body", version: 2 };
  const placeholder = markItemIdentityOnly({ ...body, text: "" });
  const held = [{ id: "a", status: "completed", items: [placeholder] }];
  const items = [body, { ...body, id: "new" }, { ...body, turnId: "b" }, { ...body, resolvedAskLegacyCount: 1 }];
  const merged = mergeHistory(held, { turns: [], items }, true);
  expect(merged).toMatchObject([{ id: "a", items: [{ ...body, resolvedAskLegacyCount: 1 }] }]);
  expect(itemIsIdentityOnly(placeholder)).toBe(true);
});

test("versioned entry merge rejects older input and preserves richer equal-version text", () => {
  const held: ItemModel = { id: "item-1", turnId: "turn-1", type: "assistant", text: "known text" };
  const stale: ItemModel = { ...held, text: "stale text" };
  const omitted = markItemTextOmitted({ ...held, text: "" });

  expect(mergeTranscriptItemVersioned(held, 4, stale, 3)).toBe(held);
  expect(mergeTranscriptItemVersioned(held, 4, omitted, 4)).toMatchObject({ text: "known text" });
});

test("versioned turn merge rejects older and equal metadata without copying item arrays", () => {
  const item: ItemModel = { id: "item-1", turnId: "turn-1", type: "assistant", text: "body" };
  const held: TurnModel = { id: "turn-1", status: "completed", version: 8, items: [item] };
  expect(mergeTranscriptTurnVersioned(held, { ...held, status: "stale", version: 7, items: [] })).toBe(held);
  expect(mergeTranscriptTurnVersioned(held, { ...held, status: "equal", items: [] })).toBe(held);
  const newer = mergeTranscriptTurnVersioned(held, { ...held, status: "new", version: 9, items: [] });
  expect(newer).toMatchObject({ status: "new", version: 9 });
  expect(newer.items).toBe(held.items);
});

test("hydrateThread carries the snapshot plugin diagnostics into ThreadModel", () => {
  const model = testHydrate({
    evener: {
      ref: "ref_t",
      capabilities: CAPABILITIES,
      queue: {},
      diagnostics: {
        plugins: [
          { name: "enabled", skillCount: 1, agentCount: 0, hookCount: 0, mcpCount: 0 },
          { name: "another", skillCount: 0, agentCount: 1, hookCount: 0, mcpCount: 0 },
        ],
      },
    },
  });

  expect(model.diagnostics?.plugins?.map((plugin) => plugin.name)).toEqual(["enabled", "another"]);
});

test("hydrateThread preserves an explicit empty plugin inventory", () => {
  const model = testHydrate({
    evener: {
      ref: "ref_t",
      capabilities: CAPABILITIES,
      queue: {},
      diagnostics: { plugins: [] },
    },
  });

  expect(model.diagnostics?.plugins).toEqual([]);
});

test("hydrateThread leaves diagnostics unavailable when the wire omits them", () => {
  expect(testHydrate().diagnostics).toBeUndefined();
});

test("hydrateThread retains and copies the tool inventory, including authoritative empty", () => {
  const tools = [
    { name: "read_file", source: "core" },
    { name: "linear__search", source: "mcp:linear" },
  ];
  const model = testHydrate({ evener: { diagnostics: { tools } } });
  expect(model.diagnostics?.tools).toEqual(tools);
  tools[0]!.source = "changed";
  expect(model.diagnostics?.tools?.[0]?.source).toBe("core");
  expect(testHydrate({ evener: { diagnostics: { tools: [] } } }).diagnostics?.tools).toEqual([]);
  expect(testHydrate({ evener: { diagnostics: {} } }).diagnostics?.tools).toBeUndefined();
});

test("hydrateThread retains and copies the owning command inventory, including authoritative empty", () => {
  const commands = [{ name: "project-only", source: "project", description: "owner" }];
  const model = testHydrate({ evener: { diagnostics: { commands } } });
  expect(model.diagnostics?.commands).toEqual(commands);
  commands[0]!.description = "changed source";
  expect(model.diagnostics?.commands?.[0]?.description).toBe("owner");
  expect(testHydrate({ evener: { diagnostics: { commands: [] } } }).diagnostics?.commands).toEqual([]);
  expect(testHydrate({ evener: { diagnostics: {} } }).diagnostics?.commands).toBeUndefined();
});

test("hydrateThread retains canonical skill descriptors", () => {
  const model = testHydrate({
    evener: {
      diagnostics: {
        skills: [
          {
            name: "plugin:simplify",
            description: "rewrite",
            disableModelInvocation: false,
            userInvocable: true,
            available: true,
          },
        ],
      },
    },
  });
  expect(model.skills).toEqual([
    {
      name: "plugin:simplify",
      description: "rewrite",
      disableModelInvocation: false,
      userInvocable: true,
      available: true,
    },
  ]);
});

test("hydrateThread defaults missing skills and copies wire descriptors", () => {
  expect(testHydrate().skills).toEqual([]);

  const skills = [
    {
      name: "plugin:simplify",
      description: "rewrite",
      disableModelInvocation: false,
      userInvocable: true,
      available: true,
    },
  ];
  const model = testHydrate({ evener: { diagnostics: { skills } } });
  expect(model.skills).not.toBe(skills);
  expect(model.skills?.[0]).not.toBe(skills[0]);
});

test("stable delegate diagnostics preserve lossless fields and omit call-scoped wait reasons", () => {
  const thread = testThread();
  (thread.evener as unknown as Record<string, unknown>).diagnostics = {
    delegates: [
      {
        delegateId: "dlg_lossless",
        ownerSessionId: "sess_t",
        rootSessionId: "sess_t",
        childSessionId: "sess_child",
        transcriptRef: "local:sess_child",
        parentDelegateId: "dlg_parent",
        type: "delegate",
        lifecycle: "idle",
        phase: "idle",
        status: "idle",
        outcome: "exhausted",
        reason: "turn_budget_exhausted",
        terminal: true,
        resumable: false,
        notResumableReason: "turn_budget_exhausted",
        projectionRevision: 9,
        task: "Inspect the repo",
        description: "repository inspection",
        agentType: "explorer",
        requestedModel: "fast",
        resolvedProfileId: "anthropic",
        resolvedModel: "claude-sonnet",
        model: "anthropic/claude-sonnet",
        reasoningEffort: "high",
        originTurnId: "turn_1",
        originToolCallId: "call_1",
        originItemId: "item_1",
        runStartedAt: "2026-08-15T10:00:00Z",
        runEndedAt: "2026-08-15T10:01:00Z",
        latestActivityAt: "2026-08-15T10:00:59Z",
        runningForMs: null,
        quietForMs: 1000,
        durationMs: 60000,
        packetKind: "communicate",
        message: null,
        structuredResult: null,
        structuredResultValid: true,
        structuredResultReason: "explicit null",
        warnings: ["warning one"],
        diagnostics: ["observer armed"],
        exhaustionBudget: "turns",
        exhaustionLimit: 12,
        exhaustionResumable: false,
        delegationAllowance: 2,
        parentWatchGranted: true,
        usage: { inputTokens: 41, outputTokens: 7, cacheReadTokens: 3, totalTokens: 48 },
        worktree: { path: "/tmp/wt", branch: "delegate/dlg_lossless", headSha: "abc", ahead: 2, dirty: true },
        waitIgnoredReason: "must never enter stable state",
      },
    ],
    turnSlots: { inUse: 1, cap: 4, jobs: 2, driveTurns: 1 },
  };

  const model = hydrateThread({ thread }, thread.evener.ref, 1000) as ThreadModel & {
    delegates?: Array<Record<string, unknown>>;
    turnSlots?: Record<string, unknown>;
  };

  expect(model.delegates).toHaveLength(1);
  expect(model.delegates?.[0]).toMatchObject({
    delegateId: "dlg_lossless",
    message: null,
    structuredResult: null,
    structuredResultValid: true,
    structuredResultReason: "explicit null",
    exhaustionBudget: "turns",
    exhaustionLimit: 12,
    exhaustionResumable: false,
    runningForMs: null,
    quietForMs: 1000,
    durationMs: 60000,
    usage: { inputTokens: 41, outputTokens: 7, cacheReadTokens: 3, totalTokens: 48 },
    worktree: { path: "/tmp/wt", branch: "delegate/dlg_lossless", headSha: "abc", ahead: 2, dirty: true },
    warnings: ["warning one"],
    diagnostics: ["observer armed"],
    delegationAllowance: 2,
    parentWatchGranted: true,
  });
  expect(model.delegates?.[0]).not.toHaveProperty("waitIgnoredReason");
  expect(model.turnSlots).toEqual({ inUse: 1, cap: 4, jobs: 2, driveTurns: 1 });
});

// transcriptEntryIndex is the item's 1-based position in the parent
// transcript's entry list (appwire.ThreadItem.TranscriptEntryIndex), and it is
// the ONLY field that names a fork divergence position: thread/fork's
// sourceTurnId is read as that index, while a LIVE turn id is numbered off a
// different counter entirely. The model must therefore carry it through
// verbatim rather than leaving renderers to reach for turnId.
test("wire items carry transcriptEntryIndex into the model - it is what thread/fork's divergence position is read from", () => {
  let model = testHydrateV6();
  model = applyHistory(
    model,
    {
      turns: [{ id: "turn_2", status: "inProgress", itemsView: "" }],
    },
    1001,
  );
  model = applyHistory(
    model,
    {
      items: [
        {
          ...{
            type: "userMessage",
            id: "item_user",
            turnId: "turn_2",
            transcriptEntryIndex: 5,
            text: "second task",
            status: "completed",
          },
          turnId: "turn_2",
        },
      ],
    },
    1002,
  );
  expect(itemAt(turnAt(model, 0), 0).transcriptEntryIndex).toBe(5);

  // Absent on the wire stays absent in the model: a missing index means "this
  // entry has no persisted transcript position", never entry 0.
  const hydrated = hydrateThread(
    {
      thread: testThread({
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "full",
            items: [{ id: "item_a", turnId: "turn_1", type: "userMessage", text: "hello" }],
          },
        ],
      }),
    },
    "ref_t",
    1000,
  );
  expect(itemAt(turnAt(hydrated, 0), 0).transcriptEntryIndex).toBeUndefined();
});

test("hydrateThread resolves a sha-bearing image without a stamped url to the serving session's image route", () => {
  const model = hydrateWithShaImage();
  expect(model.imageSessionId).toBe("sess_t");
  expect(itemAt(turnAt(model, 0), 0).images).toEqual([
    { src: `/s/sess_t/images/${SHA_IMAGE}`, name: "photo.png", path: undefined },
  ]);
});

test("hydrateThread trims a whitespace-padded sessionId and falls back to the trimmed thread id", () => {
  // stampThreadImageURLs (output_images.go) trims both (strings.TrimSpace):
  // a padded-but-blank "  " session id must fall back to the thread id, and
  // a clean thread id must survive — neither may escape to a /s/%20... route.
  const blankPadded = testHydrate({ id: "thr_t", sessionId: "   " });
  expect(blankPadded.imageSessionId).toBe("thr_t");
  const padded = testHydrate({ id: "  thr_t  ", sessionId: "  sess_t  " });
  expect(padded.imageSessionId).toBe("sess_t");
});

type HydrateItemFieldRow = {
  name: string;
  field: keyof ItemModel;
  turnId: string;
  itemsView: "full" | "default";
  wireItem: ThreadItem;
  expected: unknown;
};

const hydrateItemFieldRows: HydrateItemFieldRow[] = [
  {
    name: "hydrateThread leaves images unset when the wire carries an empty input-images list",
    field: "images",
    turnId: "turn_1",
    itemsView: "default",
    wireItem: {
      id: "user-item",
      turnId: "turn_1",
      type: "userMessage",
      text: "look",
      status: "completed",
      images: [],
    },
    expected: undefined,
  },
  {
    name: "hydrateThread maps a settled item's error onto the model",
    field: "error",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      type: "commandExecution",
      id: "item_tool",
      turnId: "turn_1",
      toolName: "run_tests",
      callId: "call_1",
      error: "exit status 1",
      status: "completed",
    },
    expected: "exit status 1",
  },
  {
    name: "hydrateThread maps a settled item's exitCode onto the model",
    field: "exitCode",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      type: "commandExecution",
      id: "item_tool",
      turnId: "turn_1",
      toolName: "shell",
      callId: "call_1",
      output: "ok",
      exitCode: 0,
      status: "completed",
    },
    expected: 0,
  },
  {
    name: "hydrateThread maps the wire description onto the item",
    field: "description",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_tool_1_0",
      type: "commandExecution",
      toolName: "delegate",
      callId: "c1",
      description: "audit the reducer",
      status: "completed",
    },
    expected: "audit the reducer",
  },
  {
    name: "hydrateThread maps the wire eventKind onto the item",
    field: "eventKind",
    turnId: "turn_system",
    itemsView: "full",
    wireItem: {
      id: "item_system_prompt",
      type: "systemMessage",
      text: "You are Evener.",
      eventKind: "system_prompt",
      status: "completed",
    },
    expected: "system_prompt",
  },
  {
    name: "hydrateThread maps the wire conversationInputIds onto the item",
    field: "conversationInputIds",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_user_1",
      type: "userMessage",
      text: "promoted message",
      clientMutationId: "promotion-control",
      conversationInputIds: ["client:original-queue"],
      status: "completed",
    },
    expected: ["client:original-queue"],
  },
  {
    name: "hydrateThread maps the wire observation's answerToTurnIds onto the item",
    field: "answerToTurnIds",
    turnId: "turn_2",
    itemsView: "full",
    wireItem: {
      id: "item_user_2",
      type: "userMessage",
      turnId: "turn_2",
      text: '[answers]\n1. [Deploy?] → "Yes"',
      status: "completed",
      observation: { ref: "", turnId: "turn_2", answerToTurnIds: ["turn_1"], causalKnown: false },
    },
    expected: ["turn_1"],
  },
  {
    name: "hydrateThread leaves answerToTurnIds absent when the wire carries no observation",
    field: "answerToTurnIds",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_user_1",
      type: "userMessage",
      text: "plain message",
      status: "completed",
    },
    expected: undefined,
  },
  {
    name: "hydrateThread maps the wire raw detail onto the item",
    field: "raw",
    turnId: "turn_timings",
    itemsView: "full",
    wireItem: {
      id: "item_round_timings_1",
      type: "systemMessage",
      text: "Round 0 total=1.5s llm=1.2s",
      eventKind: "round_timings",
      raw: { roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 } },
      status: "completed",
    },
    expected: { roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 } },
  },
  {
    name: "hydrateThread maps the wire steeringKind onto the item",
    field: "steeringKind",
    turnId: "turn_0",
    itemsView: "full",
    wireItem: {
      id: "item_steering_0",
      type: "steering",
      text: "done",
      steeringKind: "tasks-done",
      status: "completed",
    },
    expected: "tasks-done",
  },
  {
    name: "hydrateThread preserves clientMutationId on the item",
    field: "clientMutationId",
    turnId: "turn_1",
    itemsView: "full",
    wireItem: {
      id: "item_a",
      turnId: "turn_1",
      type: "userMessage",
      text: "hello",
      clientMutationId: "mutation-a",
    },
    expected: "mutation-a",
  },
];

test.each(hydrateItemFieldRows)("$name", (row) => {
  const model = hydrateThread(
    {
      thread: testThread({
        turns: [
          {
            id: row.turnId,
            status: "completed",
            itemsView: row.itemsView,
            items: [row.wireItem],
          },
        ],
      }),
    },
    "ref_t",
    1000,
  );
  const actual = itemAt(turnAt(model, 0), 0)[row.field];
  if (row.expected === undefined) {
    expect(actual).toBeUndefined();
  } else {
    expect(actual).toEqual(row.expected);
  }
});

// A hydrate reads an empty input-images list the same way a live frame does: as
// absence. The wire rarely sends one — `appwire.ThreadItem.Images` is
// `json:",omitempty"` and the producers send nil — but a real fixture does
// (`fixtures/tool-and-jobs.jsonl:4`), and folding it to absent is what keeps an
// older page's images from being erased on merge.
test("an empty input-images list on the wire leaves the item's images unset", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "default",
        items: [
          {
            id: "user-item",
            turnId: "turn_1",
            type: "userMessage",
            text: "look",
            status: "completed",
            images: [],
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).images).toBeUndefined();
});

test("hydrateThread maps a settled item's error onto the model (snapshot path)", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            type: "commandExecution",
            id: "item_tool",
            turnId: "turn_1",
            toolName: "run_tests",
            callId: "call_1",
            error: "exit status 1",
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).error).toBe("exit status 1");
});

test("hydrateThread maps a settled item's exitCode onto the model (snapshot path)", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            type: "commandExecution",
            id: "item_tool",
            turnId: "turn_1",
            toolName: "shell",
            callId: "call_1",
            output: "ok",
            exitCode: 0,
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  // A real typed 0 must round-trip as 0, never collapse to undefined — the
  // descriptor distinguishes "ran, exit 0" from "no code (backgrounded)".
  expect(itemAt(turnAt(model, 0), 0).exitCode).toBe(0);
});

// A tool-call's intent crosses the wire as ThreadItem.description (set
// server-side, e.g. delegate's mandate); wireItemToModel historically dropped
// it. The model must carry it so the subagent Activity feed can render each
// child tool-call's intent (§4.2). Both hydrate and live paths fold through
// wireItemToModel, so the snapshot path proves the carry.
test("wireItemToModel carries the wire description (tool-call intent) onto the item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_1_0",
            type: "commandExecution",
            toolName: "delegate",
            callId: "c1",
            description: "audit the reducer",
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).description).toBe("audit the reducer");
});

// systemMessage items carry a stable typed discriminator, ThreadItem.eventKind
// (appwire.ThreadItemEventKind*), naming what happened — "system_prompt",
// "compaction", etc. wireItemToModel historically dropped it, forcing the
// transcript renderer to guess scaffold items from their char count. The model
// must carry it so classification is by wire type, not a heuristic.
test("wireItemToModel carries the wire eventKind (scaffold/system discriminator) onto the item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_system",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_system_prompt",
            type: "systemMessage",
            text: "You are Evener.",
            eventKind: "system_prompt",
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).eventKind).toBe("system_prompt");
});

// A system item can attach structured detail behind its prose text, e.g. a
// A promotion or drain records its own clientMutationId but inherits the
// consumed queue entry's conversation input ids. That lineage is the only tie
// between a recorded message and the queue row it replaced, so the model must
// carry it or a carried row can never retire.
test("wireItemToModel carries the wire conversationInputIds lineage onto the item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_user_1",
            type: "userMessage",
            text: "promoted message",
            clientMutationId: "promotion-control",
            conversationInputIds: ["client:original-queue"],
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).conversationInputIds).toEqual(["client:original-queue"]);
});

// An answered ask round's reply crosses the wire carrying
// ThreadItem.observation (appwire.SessionObservationMetadata), whose
// answerToTurnIds name the pending question executions the accepted input
// resolved — the server-stamped link from the reply to the round it answers
// (issue #5836). wireItemToModel historically dropped the whole observation,
// so no frontend surface could tell an answered round's reply from any other
// message; every answer-aware read had to match the fragile "[answers]" text
// shape instead. Both hydrate and live paths fold through wireItemToModel, so
// the snapshot path proves the carry.
test("wireItemToModel carries the wire observation's answer link onto the item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_2",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_user_2",
            type: "userMessage",
            turnId: "turn_2",
            text: '[answers]\n1. [Deploy?] → "Yes"',
            status: "completed",
            observation: { ref: "", turnId: "turn_2", answerToTurnIds: ["turn_1"], causalKnown: false },
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).answerToTurnIds).toEqual(["turn_1"]);
});

// The link is set only when the wire carried it, like conversationInputIds: an
// item with no observation (a pre-#5498 daemon, or any ordinary message) keeps
// the field absent rather than reading as "answers nothing".
test("an item whose wire carried no observation keeps the answer link absent", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [{ id: "item_user_1", type: "userMessage", text: "plain message", status: "completed" }],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).answerToTurnIds).toBeUndefined();
});

// A model call waiting out a usage limit is a WORKING session whose daemon
// samples the wait into the same failure summary a failed turn carries, with
// the instant it resumes by itself. A reload has only that read: the modelRetry
// notification that explained the wait live is gone. Carrying the instant on
// the model is what lets the pane still say when the call resumes instead of
// reading the session as silent and possibly stalled.
test("a reload rehydrates the instant a usage-limit wait resumes from the read's failure summary", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const thread = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt, waitStartedAt: 1 } },
  });

  const reloaded = hydrateThread({ thread }, thread.evener.ref, 1000);

  expect(reloaded.quotaResumesAt).toBe(new Date(resumesAt).toISOString());
  expect(reloaded.quotaWaitStartedAt).toBe(1);
  // The live retry state is ephemeral by design (the read carries none), which
  // is exactly why the instant cannot live on it.
  expect(reloaded.modelRetry).toBeUndefined();
});

// The anti-installation contract's read half: a daemon that predates the
// stamp sends the failure summary with a resume instant and no stamp, and that
// summary installs NOTHING on the pane's model — no deadline at hydrate, so a
// cold reload shows no wait in the pane. The sidebar's row still shows the
// wait from the owning root's roster sample, which is a different producer
// this merge never touches. This is the documented limitation: an older
// daemon shows no wait in the pane, period.
test("an unstamped failure summary installs no deadline on hydrate", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const thread = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt } },
  });

  const reloaded = hydrateThread({ thread }, thread.evener.ref, 1000);

  expect(reloaded.quotaResumesAt).toBeUndefined();
  expect(reloaded.quotaWaitStartedAt).toBeUndefined();
  expect(reloaded.modelRetry).toBeUndefined();
});

// The same gate on the live merge: an unstamped read's deadline installs
// nothing. A daemon that predates the stamp never stamps its own waits, so a
// model holding a stamped wait cannot meet one of its reads (the wait's
// producer and the read's producer are the same daemon); the shape to pin is
// the install refusal itself — the merge leaves a wait-free model exactly as
// it was, and a hold that predates the cut is unaffected.
test("an unstamped read's deadline installs nothing through the merge", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const legacyRead = testThread({
    status: { type: "active" },
    evener: { activeTurnId: "turn_1", failure: { title: "Usage limit reached", resumesAt: resumesAt + 3_600_000 } },
  });
  const after = applyReadResponse(model, { thread: legacyRead }, 2000);

  // Nothing installed: no deadline, no stamp, no chip.
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The wait ends at its reset OR early - a steer or a model switch retries at
// once - so a later read whose failure names no resume time must clear the
// instant rather than leave the pane counting down a wait that already ended.
test("a later read whose failure names no resume time clears the held instant", () => {
  const resumesAt = Date.parse("2026-11-07T14:30:00Z");
  const waiting = testThread({
    status: { type: "active" },
    evener: { failure: { title: "Usage limit reached", resumesAt, waitStartedAt: 1 } },
  });
  const held = hydrateThread({ thread: waiting }, waiting.evener.ref, 1000);
  expect(held.quotaResumesAt).toBeDefined();
  expect(held.quotaWaitStartedAt).toBe(1);

  const resumed = testThread({ status: { type: "active" } });
  const after = applyReadResponse(held, { thread: resumed }, 2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
});

// A read is the authority on which wait stands: the server refreshes the
// failure facet before taking the read cut, so a read carrying a NEWER
// stamped wait retires the older wait the model still holds — chip,
// deadline and stamp together — and adopts the newer wait's own facts.
test("a read carrying a newer stamped wait retires the older wait's retry", () => {
  const firstDeadline = Date.parse("2026-11-07T14:30:00Z");
  const secondDeadline = Date.parse("2026-11-07T20:30:00Z");
  // The pane holds the first wait live: chip from its start announcement.
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 1,
      resumesAt: firstDeadline,
      model: "first/model",
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.modelRetry?.model).toBe("first/model");

  // The read the daemon answers mid-second-wait: its failure summary carries
  // the second wait's stamp and instant.
  const second = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: secondDeadline, waitStartedAt: 2 },
    },
  });
  const after = applyReadResponse(model, { thread: second }, 2000);

  expect(after.quotaWaitStartedAt).toBe(2);
  expect(after.quotaResumesAt).toBe(new Date(secondDeadline).toISOString());
  // The older wait's chip went with it: the read carries no chip metadata,
  // and the older wait's model tag must not answer for the newer wait.
  expect(after.modelRetry?.model).toBeUndefined();
});

// A read whose failure names no wait clears the held wait's whole record and
// records the ended stamp from the wait it dropped, so a later buffered frame
// or read that still captured the ended wait cannot restamp it. The wait's own
// positive-delay chip retires with it even though the read still names the
// retrying turn running: this read discovered the wait had ended before its
// wake reached this client, so the chip is the ended wait's metadata, not the
// retry's progress.
test("a wait-free read clears the held stamped wait and records its ended stamp", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(4);

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
  expect(after.modelRetry).toBeUndefined();
});

// A read that captured the wait while it still stood must be refused by the
// retirement marker, not re-admitted: this is the delayed-read race the
// ended stamp exists for (an early wake cleared the pane, the in-flight read
// still shows the wait).
test("a read still naming an ended wait's stamp does not resurrect it", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      resumesAt: deadline,
    }),
    1500,
  );
  // The wake ends the wait before the read's response arrives.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaWaitEndedStamp).toBe(5);

  // The read's cut was taken while the wait stood: its failure summary still
  // names the ended wait's stamp and instant.
  const staleRead = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 5 },
    },
  });
  const after = applyReadResponse(model, { thread: staleRead }, 2000);
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(5);
});

// The held state: boot generation "1" has a stamped quota
// wait (stamp 5) that its zero-delay wake already ended, so the model carries
// the retirement marker into whatever read applies next.
function endedQuotaWaitOnBootOne(): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = hydrateThread(
    {
      thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
    },
    "ref_t",
    1000,
  );
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      resumesAt: deadline,
    }),
    1500,
  );
  return applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 5,
      delayMs: 0,
    }),
    1600,
  );
}

// The first accepted read after a daemon restart can already
// show the new boot's wait. The merge spreads the reconciliation's fields
// over the held model, and nothing in the read names the previous boot's
// retirement marker, so the marker must be cleared explicitly or it outlives
// the runtime that minted it and hides the new boot's later waits.
test("a boot-restart read that installs the new boot's first wait clears the previous boot's retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = endedQuotaWaitOnBootOne();
  expect(model.history?.bootGeneration).toBe("1");
  expect(model.quotaWaitEndedStamp).toBe(5);

  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const after = applyReadResponse(model, { thread: restarted, bootGeneration: "2" }, 2000);

  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.quotaWaitEndedStamp).toBeUndefined();
});

// The same hazard through applyReadModel, where the runtime change is the
// instance id (a restored delegate behind a new daemon) rather than the boot
// generation. The fresh hydrated read names boot generation "1" too, so only
// the instance comparison can void the previous runtime's marker.
test("a read that installs a new instance's first wait clears the previous instance's retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const held: ThreadModel = { ...endedQuotaWaitOnBootOne(), instanceId: "a" };
  expect(held.quotaWaitEndedStamp).toBe(5);

  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const fresh: ThreadModel = {
    ...hydrateThread(
      { thread: restarted, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
      "ref_t",
      2000,
    ),
    instanceId: "b",
  };
  const after = applyReadModel(held, fresh);

  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.quotaWaitEndedStamp).toBeUndefined();
});

// The other side: a same-runtime read that installs a newer wait
// must keep the retirement marker. The marker refuses a later delayed read
// that still names an ended wait, and it orders only the stamps of the
// runtime that minted it.
test("a same-runtime read that installs a newer wait keeps the retirement marker", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = endedQuotaWaitOnBootOne();
  expect(model.quotaWaitEndedStamp).toBe(5);

  const sameRuntime = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 7 },
    },
  });
  const after = applyReadResponse(
    model,
    { thread: sameRuntime, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
    2000,
  );

  expect(after.quotaWaitStartedAt).toBe(7);
  expect(after.quotaWaitEndedStamp).toBe(5);
});

// The held state for the restart tests below: boot generation "1" still
// holds a stamped quota wait (stamp 1) with the live chip its start
// announcement installed. The wait has NOT ended, so the model carries no
// retirement marker yet.
function liveQuotaWaitOnBootOne(): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const model = hydrateThread(
    {
      thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
    },
    "ref_t",
    1000,
  );
  return applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 1,
      resumesAt: deadline,
      model: "wait/model",
    }),
    1500,
  );
}

// A runtime change voids every stamp the previous runtime left, so a
// wait-free first read after a restart must retire the previous runtime's
// whole wait — deadline, stamp and chip. The runtime-change guard therefore
// reads the held wait's own stamp BEFORE the stamp comparisons zero it:
// against the zeroed value the guard sees no held wait and carries the old
// deadline and chip into the new turn.
test("a wait-free read after a daemon restart retires the previous runtime's held wait", () => {
  const model = liveQuotaWaitOnBootOne();
  expect(model.history?.bootGeneration).toBe("1");
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.quotaResumesAt).toBeDefined();
  expect(model.modelRetry).toBeDefined();

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed, bootGeneration: "2" }, 2000);
  // The read applied as a replacement; the assertions below are about the
  // reconciliation that ran with it, not about a discarded read.
  expect(after.history?.bootGeneration).toBe("2");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The same rule on a SECOND restart. The read that installed boot 2's first
// wait cleared boot 1's retirement marker, so a guard that checked only the
// marker would miss the wait boot 2 still holds: the original held stamp is
// what the guard must read.
test("a wait-free read after a second restart retires the new runtime's held wait", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  const restarted = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline, waitStartedAt: 1 },
    },
  });
  const afterRestart = applyReadResponse(endedQuotaWaitOnBootOne(), { thread: restarted, bootGeneration: "2" }, 2000);
  expect(afterRestart.quotaResumesAt).toBeDefined();
  expect(afterRestart.quotaWaitStartedAt).toBe(1);
  expect(afterRestart.quotaWaitEndedStamp).toBeUndefined();

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(afterRestart, { thread: resumed, bootGeneration: "3" }, 2500);
  expect(after.history?.bootGeneration).toBe("3");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// A saved-history fallback is not a runtime change: the fallback was served
// without the daemon, so its daemonless token says nothing about whether the
// live daemon still serves the held wait. The read leaves the pane's quota
// state exactly as it stands — deadline, stamp and chip alike.
test("a saved-history fallback read keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  expect(model.quotaWaitStartedAt).toBe(1);
  expect(model.modelRetry).toBeDefined();

  const fallbackRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, fallbackRead, 2000);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// The same fallback through the hydrated-model entry point: the fresh read
// names the saved index and its daemonless (empty) boot token differs from
// the held live token, which must not read as a runtime change.
test("a saved-history fallback merged through applyReadModel keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  const fallbackRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
  const fresh = hydrateThread(fallbackRead, "ref_t", 2000);
  expect(fresh.servingFacts?.servedFrom).toBe("saved-index");

  const after = applyReadModel(model, fresh);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// A SUCCESS the hub serves from the saved index without a fallback reason
// carries the daemonless token too: it names recorded history, not the live
// daemon. Against the held live token it looks like a runtime change, but it
// may neither displace the live source nor retire what that source published
// (bootGeneration.ts: a success carrying `daemonless` is saved-history
// provenance).
test("a daemonless saved-index read keeps the held quota wait and chip", () => {
  const model = liveQuotaWaitOnBootOne();
  const deadline = model.quotaResumesAt;
  const savedRead = {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } }),
    bootGeneration: "daemonless",
    epoch: 9,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, savedRead, 2000);
  // The read applied as a replacement; the assertions below are about the
  // reconciliation that ran with it, not about a discarded read.
  expect(after.lastFrameAt).toBe(2000);
  expect(after.history?.bootGeneration).toBe("daemonless");

  expect(after.quotaResumesAt).toBe(deadline);
  expect(after.quotaWaitStartedAt).toBe(1);
  expect(after.modelRetry).toBe(model.modelRetry);
});

// A live read whose window came back empty still names the live daemon: the
// hub fills the window from saved history but keeps the live boot token
// (fallbackHistoryIdentity). That is a confirmed runtime change, so the
// previous runtime's wait must not survive it — the saved window is no
// reason to keep a deadline the new daemon does not have.
test("a live-read-empty read from a restarted daemon retires the previous runtime's held wait", () => {
  const model = liveQuotaWaitOnBootOne();
  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const liveRead = {
    thread: resumed,
    bootGeneration: "2",
    epoch: 2,
    snapshot: { incarnation: "inc-2", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-empty",
    asOf: "2026-11-08T00:00:01Z",
  };
  const after = applyReadResponse(model, liveRead, 2000);
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry).toBeUndefined();
});

// The same-runtime control: a wait-free read on the runtime that minted the
// held wait still retires it and records its stamp as the retirement marker,
// so the runtime-change rule above does not swallow the ordinary retirement.
test("a wait-free same-runtime read still records the held wait's retirement marker", () => {
  const model = liveQuotaWaitOnBootOne();
  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(
    model,
    { thread: resumed, bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: 1 } },
    2000,
  );
  expect(after.lastFrameAt).toBe(2000);

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(1);
  expect(after.modelRetry).toBeUndefined();
});

// A restart retires the previous runtime's QUOTA wait, never an ordinary
// provider retry: a non-quota chip says nothing about the quota wait, and the
// reconciliation is not its authority. The reducer installs such a chip
// without clearing a held quota wait, so both can stand together.
test("a wait-free restart read keeps an ordinary provider retry chip", () => {
  let model = liveQuotaWaitOnBootOne();
  model = applyNotification(
    model,
    {
      method: "evener/thread/modelRetry",
      params: {
        threadId: "thr_t",
        ref: "ref_t",
        turnId: "turn_1",
        attempt: 2,
        maxAttempts: 3,
        delayMs: 1_000,
        errorClass: "rate_limit",
        statusCode: 429,
        groupElapsedMs: 10_000,
        attemptCap: 3,
      },
    },
    1600,
  );
  expect(model.modelRetry?.errorClass).toBe("rate_limit");
  expect(model.quotaWaitStartedAt).toBe(1);

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed, bootGeneration: "2" }, 2000);
  expect(after.history?.bootGeneration).toBe("2");

  expect(after.quotaResumesAt).toBeUndefined();
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.modelRetry?.errorClass).toBe("rate_limit");
});

// A mid-wait read refreshes the instant and keeps everything the live
// announcement gave the chip — the read carries no chip metadata of its own,
// so the model tag, elapsed sample, and receipt instant survive the refresh
// (finding: the equal-stamp branch used to strip the chip whole).
test("an equal-stamp read refreshes the deadline and keeps the live chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 21,
      resumesAt: deadline,
      model: "wait/model",
      groupElapsedMs: 42_000,
    }),
    1500,
  );
  expect(model.modelRetry?.model).toBe("wait/model");
  expect(model.modelRetry?.groupElapsedMs).toBe(42_000);

  const sameWait = testThread({
    status: { type: "active" },
    evener: {
      activeTurnId: "turn_1",
      failure: { title: "Usage limit reached", resumesAt: deadline + 1_000, waitStartedAt: 21 },
    },
  });
  const after = applyReadResponse(model, { thread: sameWait }, 2000);

  expect(after.quotaResumesAt).toBe(new Date(deadline + 1_000).toISOString());
  expect(after.quotaWaitStartedAt).toBe(21);
  // The chip and every field the live announcement set survive the refresh.
  expect(after.modelRetry?.model).toBe("wait/model");
  expect(after.modelRetry?.groupElapsedMs).toBe(42_000);
  expect(after.modelRetry?.receivedAt).toBe(1500);
});

// An ordinary provider retry is not a quota wait: a read that carries no wait
// facts must not retire it, whatever its error class. The wait reconciliation
// decides only quota-wait state.
test("a wait-free read keeps an ordinary provider retry", () => {
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  model = applyNotification(
    model,
    {
      method: "evener/thread/modelRetry",
      params: {
        threadId: "thr_t",
        ref: "ref_t",
        turnId: "turn_1",
        attempt: 2,
        maxAttempts: 3,
        delayMs: 1_000,
        errorClass: "rate_limit",
        statusCode: 429,
        groupElapsedMs: 10_000,
        attemptCap: 3,
      },
    },
    1500,
  );
  expect(model.modelRetry?.errorClass).toBe("rate_limit");

  const resumed = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.modelRetry?.errorClass).toBe("rate_limit");
  expect(after.modelRetry?.attempt).toBe(2);
});

// The wake's zero-delay chip is the retry's progress state, and a read that
// still names that retrying turn running is not news about the call: the chip
// stands (the test below). A read that names NO active turn — or another
// turn, or one whose runtime changed — no longer names the retrying call
// running, so the leftover chip is the ended wait's last artifact and the read
// retires it: the read is the authority on presence, and a chip left over
// from an ended wait would show stale retry progress with nothing behind it.
// An ordinary provider retry's chip is not this reconciliation's to retire
// (the test above).
test("a wait-free read that no longer names the retrying turn retires the leftover zero-delay chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  expect(model.quotaWaitStartedAt).toBe(4);
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaResumesAt).toBeUndefined();
  expect(model.modelRetry?.delayMs).toBe(0);
  expect(model.quotaWaitEndedStamp).toBe(4);

  // The wait-free read names no active turn, so it does not name the
  // retrying call running: the leftover chip retires.
  const resumed = testThread({ status: { type: "active" } });
  const after = applyReadResponse(model, { thread: resumed }, 2000);
  expect(after.modelRetry).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
});

// The wake's zero-delay chip is the retry's PROGRESS state, not the wait's own
// metadata, so a read that lands while the resumed call is still in flight
// (it still names the same turn running on the same runtime) is not news
// about the call: the chip and its receipt instant survive. The status fold
// draws the same line — reducer.ts's endedWaitChip retires only the chip's
// positive delay.
test("a wait-free read of the same running turn keeps the wake's zero-delay chip", () => {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model = testHydrate({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  expect(model.quotaResumesAt).toBeUndefined();
  expect(model.modelRetry?.delayMs).toBe(0);
  expect(model.quotaWaitEndedStamp).toBe(4);

  // The read lands mid-retry: the retrying call's turn is still the running
  // one, so the read says nothing about the call.
  const read = testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" } });
  const after = applyReadResponse(model, { thread: read }, 2000);

  expect(after.modelRetry).toBeDefined();
  expect(after.modelRetry?.delayMs).toBe(0);
  expect(after.modelRetry?.attempt).toBe(1);
  expect(after.modelRetry?.receivedAt).toBe(1600);
  expect(after.quotaWaitStartedAt).toBeUndefined();
  expect(after.quotaWaitEndedStamp).toBe(4);
  expect(after.quotaResumesAt).toBeUndefined();
});

// The retrying turn as a read reports it: the pre-wake steer the client
// already holds, plus whatever the read carries now.
type RetryReadItem = {
  id: string;
  type: "userMessage" | "agentMessage" | "reasoning" | "commandExecution" | "steering";
  version?: number;
};

function retryReadTurn(items: RetryReadItem[]): Turn {
  return {
    id: "turn_1",
    status: "active",
    itemsView: "fragment",
    items: items.map((item) => ({
      id: item.id,
      turnId: "turn_1",
      type: item.type,
      text: item.id,
      status: "completed",
      version: item.version,
    })),
  } as Turn;
}

// The held state the new tests share: turn_1 running, holding the pre-wake
// steer; the wait starts (stamp 4) and its wake leaves the zero-delay chip and
// the ended stamp 4 — copied from the two tests above.
function modelAwaitingRetriedOutput(start?: ThreadModel): ThreadModel {
  const deadline = Date.parse("2026-11-07T14:30:00Z");
  let model =
    start ??
    testHydrate({
      status: { type: "active" },
      evener: { activeTurnId: "turn_1" },
      turns: [retryReadTurn([{ id: "item_user", type: "userMessage" }])],
    });
  // The wait starts...
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      resumesAt: deadline,
    }),
    1500,
  );
  // ...and its wake clears the hold, leaving the progress chip and the ended
  // stamp.
  model = applyNotification(
    model,
    quotaRetry({
      turnId: "turn_1",
      waitStartedAt: 4,
      delayMs: 0,
    }),
    1600,
  );
  return model;
}

// The retried call as a recovering read reports it: the pre-wake steer the
// client already holds, plus the post-wake output it does not.
function retriedOutputTurn(): Turn {
  return retryReadTurn([
    { id: "item_user", type: "userMessage" },
    { id: "item_out", type: "agentMessage", version: 6 },
  ]);
}

function liveReadOfRetriedOutput(): Thread {
  return testThread({
    status: { type: "active" },
    evener: { activeTurnId: "turn_1" },
    turns: [retriedOutputTurn()],
  });
}

// A read the hub serves from the saved index because the live read failed. It
// names no live daemon and may not retire the held wait (#7338), but it carries
// the retried call's post-wake output all the same.
function savedFallbackRead(turns: Turn[]) {
  return {
    thread: testThread({ status: { type: "active" }, evener: { activeTurnId: "turn_1" }, turns }),
    bootGeneration: "",
    epoch: 0,
    snapshot: { incarnation: "saved-inc", length: 1 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
}

type PostWakeReadRow = {
  name: string;
  entryPoint: "applyReadResponse" | "applyReadModel";
  heldItems: RetryReadItem[];
  heldV6?: boolean;
  pruneHeld?: boolean;
  fallback?: "applyReadResponse" | "applyReadModel";
  fallbackAdoptsOutput?: boolean;
  readItems: RetryReadItem[];
  outcome: "retired" | "kept";
  checkResumesAt?: boolean;
  checkReceipt?: boolean;
};

const postWakeReadRows: PostWakeReadRow[] = [
  {
    name: "a wait-free read that shows post-wake model output in the retrying turn retires the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
    checkResumesAt: true,
  },
  {
    name: "a wait-free read that re-issues a model-output item at a higher version retires the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    name: "a pruned background model keeps the zero-delay chip when the read restores an already-recorded row",
    entryPoint: "applyReadResponse",
    heldItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    heldV6: true,
    pruneHeld: true,
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 3 },
    ],
    outcome: "kept",
  },
  {
    name: "applyReadModel retires the zero-delay chip when the hydrated read shows new model output",
    entryPoint: "applyReadModel",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    name: "a saved-index fallback read cannot consume the post-wake output a later live read retires the chip with",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    fallback: "applyReadResponse",
    fallbackAdoptsOutput: true,
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    name: "applyReadModel keeps the post-wake output evidence across a saved-index fallback merge",
    entryPoint: "applyReadModel",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    heldV6: true,
    fallback: "applyReadModel",
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_out", type: "agentMessage", version: 6 },
    ],
    outcome: "retired",
  },
  {
    name: "a wait-free read that shows only already-held items in the retrying turn keeps the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [{ id: "item_user", type: "userMessage" }],
    outcome: "kept",
    checkReceipt: true,
  },
  {
    name: "a wait-free read that adds only a user steer to the retrying turn keeps the zero-delay chip",
    entryPoint: "applyReadResponse",
    heldItems: [{ id: "item_user", type: "userMessage" }],
    readItems: [
      { id: "item_user", type: "userMessage" },
      { id: "item_steer", type: "steering" },
    ],
    outcome: "kept",
    checkReceipt: true,
  },
];

test.each(postWakeReadRows)("$name", (row) => {
  const held = row.heldV6
    ? hydrateThread(
        {
          thread: testThread({
            status: { type: "active" },
            evener: { activeTurnId: "turn_1" },
            turns: [retryReadTurn(row.heldItems)],
          }),
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length: 1 },
        },
        "ref_t",
        1000,
      )
    : testHydrate({
        status: { type: "active" },
        evener: { activeTurnId: "turn_1" },
        turns: [retryReadTurn(row.heldItems)],
      });
  let model = modelAwaitingRetriedOutput(held);
  if (row.pruneHeld) {
    model = pruneBackgroundHistoryBodies(model);
    // The pruned display hides the row; recorded history still holds it.
    expect(model.turns.flatMap((turn) => turn.items).map((item) => item.id)).not.toContain("item_out");
    expect(model.history?.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("item_out");
  }

  const readThread = () =>
    testThread({
      status: { type: "active" },
      evener: { activeTurnId: "turn_1" },
      turns: [retryReadTurn(row.readItems)],
    });
  let after: ThreadModel;
  if (row.fallback) {
    const afterFallback =
      row.fallback === "applyReadResponse"
        ? applyReadResponse(model, savedFallbackRead([retriedOutputTurn()]), 2000)
        : applyReadModel(model, hydrateThread(savedFallbackRead([retriedOutputTurn()]), "ref_t", 2000));
    // The saved read may not retire the live wait's chip...
    expect(afterFallback.modelRetry?.delayMs).toBe(0);
    if (row.fallbackAdoptsOutput) {
      // ...but its merge did adopt the post-wake output into held history.
      expect(afterFallback.history?.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("item_out");
    }

    const liveRead = liveReadOfRetriedOutput();
    after =
      row.entryPoint === "applyReadResponse"
        ? applyReadResponse(afterFallback, { thread: liveRead }, 3000)
        : applyReadModel(
            afterFallback,
            hydrateThread(
              {
                thread: liveRead,
                bootGeneration: "1",
                epoch: 1,
                snapshot: { incarnation: "inc-1", length: 1 },
              },
              "ref_t",
              3000,
            ),
          );
  } else if (row.entryPoint === "applyReadResponse") {
    after = applyReadResponse(model, { thread: readThread() }, 2000);
  } else {
    after = applyReadModel(
      model,
      hydrateThread(
        {
          thread: readThread(),
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: "inc-1", length: 1 },
        },
        "ref_t",
        2000,
      ),
    );
  }

  expect(after.quotaWaitEndedStamp).toBe(4);
  if (row.outcome === "retired") {
    expect(after.modelRetry).toBeUndefined();
    if (row.checkResumesAt) {
      expect(after.quotaResumesAt).toBeUndefined();
    }
  } else {
    expect(after.modelRetry?.delayMs).toBe(0);
    if (row.checkReceipt) {
      expect(after.modelRetry?.attempt).toBe(1);
      expect(after.modelRetry?.receivedAt).toBe(1600);
    }
  }
});

// The daemon's retired-input list is the only durable evidence that a canceled
// message will never reach history. A read snapshot must carry it, or the
// client can never retire the row that message left behind.
test("a read snapshot carries the daemon's conversation provenance onto the model", () => {
  const thread = testThread({
    evener: {
      conversationProvenance: {
        version: 1,
        authoritative: true,
        instanceId: "instance_1",
        revision: 7,
        consumedFrontierId: "",
        admittedInputs: [],
        retiredInputs: ["client:canceled-message"],
        frontiers: [],
      },
    },
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(model.conversationProvenance?.retiredInputs).toEqual(["client:canceled-message"]);
});

// A system item can attach structured detail behind its prose text, e.g. a
// round_timings item's per-phase durations (ThreadItem.raw) or a
// compaction item's before/after counts. wireItemToModel historically dropped
// it, forcing a renderer to re-parse numbers out of human-readable text. The
// model must carry it so a renderer can read the real numbers instead.
test("wireItemToModel carries the wire raw (structured system-item detail) onto the item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_timings",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_round_timings_1",
            type: "systemMessage",
            text: "Round 0 total=1.5s llm=1.2s",
            eventKind: "round_timings",
            raw: { roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 } },
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).raw).toEqual({
    roundTimings: { round: 0, total_round_ns: 1_500_000_000, llm_call_ns: 1_200_000_000 },
  });
});

// A reloaded transcript must label a steer the same way the live one did.
// internal/apptranscript persists ThreadItem.steeringKind alongside the
// steering item (Task 2); wireItemToModel must carry it through on the
// snapshot path exactly as it does for description/eventKind/raw above, or
// the label would work live and vanish on refresh.
test("a reloaded steering item carries steeringKind from the snapshot", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_0",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_steering_0",
            type: "steering",
            text: "done",
            steeringKind: "tasks-done",
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);
  expect(itemAt(turnAt(model, 0), 0).steeringKind).toBe("tasks-done");
});

// On reload, apptranscript.TurnsFromFile mints one wire turn per transcript
// entry, so a tool CALL (assistant entry) and its RESULT (tool-results entry)
// arrive as two items sharing a callId, with different ids, in separate turns.
// The Go contract says "the client merges the two by call id"; the reducer must
// collapse them into the single item the live path already produces, and drop
// the now-empty result turn so its TurnSeparator disappears.
test("reload merges a tool CALL and its RESULT (separate turns, same callId) into one item", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_1_0",
            type: "commandExecution",
            toolName: "shell",
            callId: "call_A",
            argumentsJson: JSON.stringify({ command: "make test" }),
            startedAt: 1,
            status: "inProgress",
          },
        ],
      },
      {
        id: "turn_2",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_result_2_0",
            type: "commandExecution",
            toolName: "shell",
            callId: "call_A",
            output: "ok",
            exitCode: 0,
            completedAt: 2,
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 0);

  // Exactly one tool item survives, carrying both halves.
  const items = model.turns.flatMap((t) => t.items).filter((i) => i.callId === "call_A");
  expect(items).toHaveLength(1);
  const merged = items[0];
  if (!merged) throw new Error("expected merged item");
  expect(merged.id).toBe("item_tool_1_0"); // keeps the CALL id
  expect(merged.argumentsJSON).toBe(JSON.stringify({ command: "make test" })); // from the CALL
  expect(merged.output).toBe("ok"); // from the RESULT
  expect(merged.exitCode).toBe(0); // from the RESULT
  expect(merged.status).toBe("completed"); // settled from the RESULT
  expect(merged.startedAt).toBeTruthy(); // carried from the CALL half
  expect(merged.completedAt).toBeTruthy(); // carried from the RESULT half

  // The now-empty result turn is gone, so only one turn (and one separator) remains.
  expect(model.turns).toHaveLength(1);
});

test("reload merges a tool RESULT's raw state into the CALL item (hydration preserves structured raw)", () => {
  const delegateRaw = { id: "dlg_42", type: "delegate", status: "running", task: "do work" };
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_1_0",
            type: "commandExecution",
            toolName: "job_status",
            callId: "call_B",
            argumentsJson: JSON.stringify({ target: "dlg_42" }),
            startedAt: 1,
            status: "inProgress",
          },
        ],
      },
      {
        id: "turn_2",
        status: "completed",
        itemsView: "full",
        items: [
          {
            id: "item_tool_result_2_0",
            type: "commandExecution",
            toolName: "job_status",
            callId: "call_B",
            output: JSON.stringify(delegateRaw),
            raw: delegateRaw,
            completedAt: 2,
            status: "completed",
          },
        ],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 0);
  const items = model.turns.flatMap((t) => t.items).filter((i) => i.callId === "call_B");
  expect(items).toHaveLength(1);
  expect(items[0]?.raw).toEqual(delegateRaw); // raw from the RESULT survives the merge
});

type HydrateThreadFieldRow = {
  name: string;
  field: keyof ThreadModel;
  source?: "evener" | "thread";
  wireValue: unknown;
  expected: unknown;
  whenAbsent: unknown;
  withdraw?: boolean;
};

const hydrateThreadFieldRows: HydrateThreadFieldRow[] = [
  {
    name: "hydrateThread maps conversationProvenance verbatim from thread.evener",
    field: "conversationProvenance",
    wireValue: {
      version: 1,
      authoritative: true,
      instanceId: "instance_1",
      revision: 7,
      consumedFrontierId: "",
      admittedInputs: [],
      retiredInputs: ["client:canceled-message"],
      frontiers: [],
    },
    expected: {
      version: 1,
      authoritative: true,
      instanceId: "instance_1",
      revision: 7,
      consumedFrontierId: "",
      admittedInputs: [],
      retiredInputs: ["client:canceled-message"],
      frontiers: [],
    },
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps visionModel from thread.evener and defaults absence to empty",
    field: "visionModel",
    wireValue: "anthropic/claude-haiku-4-5",
    expected: "anthropic/claude-haiku-4-5",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps access from thread.evener and leaves absence absent",
    field: "access",
    wireValue: { sandbox: "workspace-write", network: false },
    expected: { sandbox: "workspace-write", network: false },
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps pendingEscalations from thread.evener and defaults absence to empty",
    field: "pendingEscalations",
    wireValue: [
      {
        threadId: "thr_t",
        ref: "ref_t",
        escalationId: "esc_1",
        mode: "exempt_denied_path",
        tool: "write_file",
        kind: "file_tool",
        deniedPath: "/etc/passwd",
      },
    ],
    expected: [
      {
        threadId: "thr_t",
        ref: "ref_t",
        escalationId: "esc_1",
        mode: "exempt_denied_path",
        tool: "write_file",
        kind: "file_tool",
        deniedPath: "/etc/passwd",
      },
    ],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps kind from thread.evener and leaves absence absent",
    field: "kind",
    wireValue: "fork",
    expected: "fork",
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps cost from thread.evener and defaults absence to null",
    field: "cost",
    wireValue: "~$1.23",
    expected: "~$1.23",
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps tasks from thread.evener and defaults absence to null",
    field: "tasks",
    wireValue: { total: 0, done: 0 },
    expected: { total: 0, done: 0 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps goal from thread.evener and defaults absence to null",
    field: "goal",
    wireValue: { status: "active", iterations: 2 },
    expected: { status: "active", iterations: 2 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps contextUsed from thread.evener and defaults absence to zero",
    field: "contextUsed",
    wireValue: 12_000,
    expected: 12_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextWindow from thread.evener and defaults absence to zero",
    field: "contextWindow",
    wireValue: 200_000,
    expected: 200_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextPressure from thread.evener and defaults absence to zero",
    field: "contextPressure",
    wireValue: 0.06,
    expected: 0.06,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps contextAssumed from thread.evener and defaults absence to false",
    field: "contextAssumed",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps usage from thread.evener and defaults absence to null",
    field: "usage",
    wireValue: { inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 },
    expected: { inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 },
    whenAbsent: null,
  },
  {
    name: "hydrateThread maps workMillis from thread.evener and defaults absence to zero",
    field: "workMillis",
    wireValue: 45_000,
    expected: 45_000,
    whenAbsent: 0,
  },
  {
    name: "hydrateThread maps activeTurnStartedAt from thread.evener to an ISO instant",
    field: "activeTurnStartedAt",
    wireValue: 1_000,
    expected: new Date(1_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps reasoningEffortLevels from thread.evener and defaults absence to empty",
    field: "reasoningEffortLevels",
    wireValue: ["low", "medium", "high"],
    expected: ["low", "medium", "high"],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps supportsReasoning from thread.evener and defaults absence to false",
    field: "supportsReasoning",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps defaultReasoningEffort from thread.evener and leaves absence absent",
    field: "defaultReasoningEffort",
    wireValue: "high",
    expected: "high",
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps capabilities verbatim from thread.evener",
    field: "capabilities",
    wireValue: CAPABILITIES,
    expected: CAPABILITIES,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps createdAt wire seconds to an ISO instant",
    field: "createdAt",
    source: "thread",
    wireValue: 1_784_829_766,
    expected: new Date(1_784_829_766_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps updatedAt wire seconds to an ISO instant",
    field: "updatedAt",
    source: "thread",
    wireValue: 1_784_872_877,
    expected: new Date(1_784_872_877_000).toISOString(),
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread treats a zero createdAt stamp as absent",
    field: "createdAt",
    source: "thread",
    wireValue: 0,
    expected: undefined,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread treats a zero updatedAt stamp as absent",
    field: "updatedAt",
    source: "thread",
    wireValue: 0,
    expected: undefined,
    whenAbsent: undefined,
  },
  {
    name: "hydrateThread maps humanNote from thread.evener and defaults absence to empty",
    field: "humanNote",
    wireValue: "human hello",
    expected: "human hello",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps agentNote from thread.evener and defaults absence to empty",
    field: "agentNote",
    wireValue: "agent hello",
    expected: "agent hello",
    whenAbsent: "",
  },
  {
    name: "hydrateThread maps sessionUrls from thread.evener and defaults absence to empty",
    field: "sessionUrls",
    wireValue: [{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }],
    expected: [{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }],
    whenAbsent: [],
  },
  {
    name: "hydrateThread maps resumeRequired from thread.evener and defaults absence to false",
    field: "resumeRequired",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps resumeOnlyFoldable from thread.evener and defaults absence to false",
    field: "resumeOnlyFoldable",
    wireValue: true,
    expected: true,
    whenAbsent: false,
  },
  {
    name: "hydrateThread maps artifactsDir from thread.evener and a withdrawn read clears it",
    field: "artifactsDir",
    wireValue: "/state/a/artifacts",
    expected: "/state/a/artifacts",
    whenAbsent: undefined,
    withdraw: true,
  },
  {
    name: "hydrateThread maps scratchDir from thread.evener and a withdrawn read clears it",
    field: "scratchDir",
    wireValue: "/tmp/evener-1000/scratch/a/a",
    expected: "/tmp/evener-1000/scratch/a/a",
    whenAbsent: undefined,
    withdraw: true,
  },
];

test.each(hydrateThreadFieldRows)("$name", (row) => {
  const present =
    row.source === "thread"
      ? testHydrate({ [row.field]: row.wireValue } as TestThreadOverrides)
      : testHydrate({ evener: { [row.field]: row.wireValue } } as TestThreadOverrides);
  const absent =
    row.source === "thread"
      ? testHydrate({ [row.field]: undefined } as TestThreadOverrides)
      : row.field === "capabilities"
        ? testHydrate({ evener: { capabilities: undefined } } as TestThreadOverrides)
        : testHydrate();

  const actual = present[row.field];
  if (row.expected === undefined) {
    expect(actual).toBeUndefined();
  } else {
    expect(actual).toEqual(row.expected);
  }
  const actualAbsent = absent[row.field];
  if (row.whenAbsent === undefined) {
    expect(actualAbsent).toBeUndefined();
  } else {
    expect(actualAbsent).toEqual(row.whenAbsent);
  }
  if (row.withdraw) {
    const clearedByModel = applyReadModel(present, testHydrate({ evener: {} }));
    expect(clearedByModel[row.field]).toBeUndefined();
    const clearedByResponse = applyReadResponse(
      present,
      {
        thread: testThread({ evener: {} }),
        requestGeneration: 1,
      } as ThreadReadResponse,
      2000,
    );
    expect(clearedByResponse[row.field]).toBeUndefined();
  }
});

test("each authoritative read replaces the saved harness identity", () => {
  const saved = testThread({ evener: { harness: "pi" } });
  const model = hydrateThread({ thread: saved }, saved.evener.ref, 1000);
  expect(model.harness).toBe("pi");
  const native = { thread: testThread({}) };
  expect(applyReadResponse(model, native, 2000)).not.toHaveProperty("harness");
  expect(applyReadModel(model, hydrateThread(native, saved.evener.ref, 2000))).not.toHaveProperty("harness");
});

test("hydrateThread carries visionModel and defaults an absent wire value", () => {
  expect(testHydrate().visionModel).toBe("");
  expect(
    testHydrate({
      evener: {
        ref: "ref_t",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        visionModel: "anthropic/claude-haiku-4-5",
      },
    }).visionModel,
  ).toBe("anthropic/claude-haiku-4-5");
});

// S15: the session's sandbox mode and network setting ride the read, for the
// Session sheet's Access section. Absent (an older daemon or hub) stays
// absent: the phone leaves the section out rather than guess.
test("hydrateThread carries the session's access and leaves an absent one out", () => {
  expect(testHydrate().access).toBeUndefined();
  expect(
    testHydrate({
      evener: {
        ref: "ref_t",
        capabilities: CAPABILITIES,
        queue: { revision: 0 },
        access: { sandbox: "workspace-write", network: false },
      },
    }).access,
  ).toEqual({ sandbox: "workspace-write", network: false });
});

// Observed reasoning timing: the wire never carries reasoning timestamps at
// all (neither the live projector nor the historical reader sets
// ThreadItem.StartedAt/CompletedAt for reasoning items), so the reducer
// stamps its own client-observed arrival times from `now` — see
// ItemModel.observedStartedAt/observedCompletedAt's doc comment in
// model.ts and the reducer's appendReasoningDelta/mergeObservedTiming/
// settleItem comments for the full rationale.

test("hydrated items never carry observed timing fields", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        itemsView: "full",
        items: [{ type: "reasoning", id: "item_r", turnId: "turn_1", text: "done thinking", status: "completed" }],
      },
    ],
  });
  const model = hydrateThread({ thread }, thread.evener.ref, 1000);

  const item = itemAt(turnAt(model, 0), 0);
  expect(item.observedStartedAt).toBeUndefined();
  expect(item.observedCompletedAt).toBeUndefined();
});

// pendingEscalations (M7): appwire/types_thread.go's ThreadEvener.PendingEscalations
// doc comment calls it the "surface-on-entry snapshot ... so a client
// entering / reconnecting to / not-having-seen-live this session surfaces
// the card(s)" and rules it a HUMAN-CLIENT field only, never part of the
// transcript. hydrateThread must therefore carry it verbatim (or default it
// to [], per the Go wire-nullable-array rule: omitempty absent means empty)
// as a THREAD-level ThreadModel field, not a turn item.

test("hydrateThread maps evener.pendingEscalations verbatim into pendingEscalations", () => {
  const escalation = testEscalation();
  const model = testHydrate({
    evener: { ref: "ref_t", capabilities: CAPABILITIES, queue: { revision: 0 }, pendingEscalations: [escalation] },
  });
  expect(model.pendingEscalations).toEqual([escalation]);
});

// EvenerThread.kind is how a past read names a fork child. The token
// fallback reads it to avoid charging the child's inherited prefix.
test("hydrateThread carries the wire's thread kind", () => {
  expect(testHydrate({ evener: { kind: "fork" } }).kind).toBe("fork");
  expect(testHydrate().kind).toBeUndefined();
});

test("hydrateThread defaults pendingEscalations to an empty array when evener.pendingEscalations is absent", () => {
  const model = testHydrate();
  expect(model.pendingEscalations).toEqual([]);
});

// EvenerThread.Cost is the session-level estimated dollar total (the sibling of
// per-turn Turn.Cost), snapshot-authoritative like usage/workMillis: only a
// wire snapshot (hydrateThread) sets it, and everything else preserves it via
// the reducer's ...model spread. It is null when the daemon omits it (no usage,
// or an uncataloged model) — an honest "unknown" the status row renders as no
// chip, never a misleading ~$0.00.
test("hydrateThread maps evener.cost into the model, null when absent", () => {
  const withCost = testHydrate({
    evener: { ref: "ref_t", capabilities: CAPABILITIES, queue: { revision: 0 }, cost: "~$1.23" },
  });
  expect(withCost.cost).toBe("~$1.23");

  expect(testHydrate().cost).toBeNull();
});

test("hydrateThread keeps absent task aggregate null and distinguishes an authoritative zero", () => {
  expect(testHydrate().tasks).toBeNull();
  expect(
    testHydrate({
      evener: { ref: "ref_t", capabilities: CAPABILITIES, queue: { revision: 0 }, tasks: { total: 0, done: 0 } },
    }).tasks,
  ).toEqual({ total: 0, done: 0 });
});

// Wave 5 T1: ThreadModel gains capabilities/goal/context*/usage/workMillis/
// activeTurnStartedAt/reasoningEffortLevels/supportsReasoning, all hydrated
// from thread.evener (appwire/types_thread.go's EvenerThread). None of
// these except reasoningEffortLevels/supportsReasoning (via
// thread/model/changed, tested above) and reasoningEffort (via
// thread/reasoning-effort/changed, tested above) ever get a live push - see
// EvenerThread's own doc comment ("read on demand ... rather than pushed on
// every event") and appwire/protocol.go's Notifications catalog, which has
// no capabilities/goal/context/usage entry at all.
test("hydrateThread maps capabilities/goal/context*/usage/workMillis/activeTurnStartedAt/reasoningEffortLevels/supportsReasoning/defaultReasoningEffort verbatim from thread.evener", () => {
  const model = testHydrate({
    evener: {
      ref: "ref_t",
      capabilities: CAPABILITIES,
      queue: { revision: 0 },
      goal: { status: "active", iterations: 2 },
      contextUsed: 12_000,
      contextWindow: 200_000,
      contextPressure: 0.06,
      contextAssumed: true,
      usage: { inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 },
      workMillis: 45_000,
      activeTurnStartedAt: 1_000,
      reasoningEffortLevels: ["low", "medium", "high"],
      supportsReasoning: true,
      defaultReasoningEffort: "high",
    },
  });

  expect(model.capabilities).toEqual(CAPABILITIES);
  expect(model.goal).toEqual({ status: "active", iterations: 2 });
  expect(model.contextUsed).toBe(12_000);
  expect(model.contextWindow).toBe(200_000);
  expect(model.contextPressure).toBe(0.06);
  expect(model.contextAssumed).toBe(true);
  // Absent on the wire — a known window, or an older daemon — reads as a
  // real window, never as an assumption.
  const unassumed = testHydrate({ evener: { ref: "ref_t", capabilities: CAPABILITIES, queue: { revision: 0 } } });
  expect(unassumed.contextAssumed).toBe(false);
  expect(model.usage).toEqual({ inputTokens: 100, outputTokens: 50, cacheReadTokens: 10, totalTokens: 160 });
  expect(model.workMillis).toBe(45_000);
  expect(model.activeTurnStartedAt).toBe(new Date(1_000).toISOString());
  expect(model.reasoningEffortLevels).toEqual(["low", "medium", "high"]);
  expect(model.supportsReasoning).toBe(true);
  expect(model.defaultReasoningEffort).toBe("high");
});

test("hydrateThread defaults the wave 5 snapshot-only fields when thread.evener omits them (old daemon / source-backed thread)", () => {
  const model = testHydrate(); // testThread()'s default evener carries none of these

  expect(model.goal).toBeNull();
  expect(model.contextUsed).toBe(0);
  expect(model.contextWindow).toBe(0);
  expect(model.contextPressure).toBe(0);
  expect(model.usage).toBeNull();
  expect(model.workMillis).toBe(0);
  expect(model.activeTurnStartedAt).toBeUndefined();
  expect(model.reasoningEffortLevels).toEqual([]);
  expect(model.supportsReasoning).toBe(false);
  expect(model.defaultReasoningEffort).toBeUndefined();
});

// Thread.createdAt/updatedAt are top-level wire fields in Unix SECONDS
// (hubcore.UnixSeconds for a past session, entry.StartedAt.Unix() for a live
// one), converted to the model's ISO-string convention like every other
// timestamp on ThreadModel. The session-details panel is what reads them.
test("hydrateThread maps the thread's created/updated wire seconds to ISO instants", () => {
  const model = testHydrate({ createdAt: 1_784_829_766, updatedAt: 1_784_872_877 });

  expect(model.createdAt).toBe(new Date(1_784_829_766_000).toISOString());
  expect(model.updatedAt).toBe(new Date(1_784_872_877_000).toISOString());
});

test("hydrateThread treats Go's zero created/updated stamps as absent rather than 1970", () => {
  const model = testHydrate({ createdAt: 0, updatedAt: 0 });

  expect(model.createdAt).toBeUndefined();
  expect(model.updatedAt).toBeUndefined();
});

test("hydrateThread preserves clientMutationId on authoritative transcript items", () => {
  const model = hydrateThread(
    {
      thread: testThread({
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "full",
            items: [
              {
                id: "item_a",
                turnId: "turn_1",
                type: "userMessage",
                text: "hello",
                clientMutationId: "mutation-a",
              },
            ],
          },
        ],
      }),
    },
    "ref_t",
    1000,
  );

  expect(model.turns[0]?.items[0]).toMatchObject({ clientMutationId: "mutation-a" });
});

test("hydrateThread maps humanNote/agentNote/sessionUrls from thread.evener", () => {
  const model = testHydrate({
    evener: {
      humanNote: "human hello",
      agentNote: "agent hello",
      sessionUrls: [{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }],
    },
  });
  expect(model.humanNote).toBe("human hello");
  expect(model.agentNote).toBe("agent hello");
  expect(model.sessionUrls).toEqual([{ id: "u1", url: "https://x.test/y", label: "x", addedBy: "agent", addedAt: 7 }]);
});

test("hydrateThread defaults notes/urls when thread.evener omits them (old daemon / source-backed thread)", () => {
  const model = testHydrate();
  expect(model.humanNote).toBe("");
  expect(model.agentNote).toBe("");
  expect(model.sessionUrls).toEqual([]);
});

// The notes write gate keys off the recovery fence, which rides the snapshot
// as thread.evener.resumeRequired (absent means not fenced). Without this the
// model cannot tell a fenced live+idle session from an editable one, since the
// SharedNotes capability is deliberately retained for reading.
test("hydrateThread carries the recovery fence from thread.evener.resumeRequired", () => {
  expect(testHydrate().resumeRequired).toBe(false);
  expect(testHydrate({ evener: { resumeRequired: true } }).resumeRequired).toBe(true);
});

// The hub's own admission answer, carried straight from the wire. It is what
// the client now keys Send on, so the model must mirror it (an absent wire
// value means not foldable, never a guess).
test("hydrateThread carries the resume-only foldable bit from thread.evener.resumeOnlyFoldable", () => {
  expect(testHydrate().resumeOnlyFoldable).toBe(false);
  expect(testHydrate({ evener: { resumeOnlyFoldable: true } }).resumeOnlyFoldable).toBe(true);
});

// The artifacts directory is snapshot state: a fresh read that withdraws it
// must clear the model's value, not keep the previous one. Fields merge over
// the existing model, so an omitted key would leave file-link actions aimed at
// a directory the hub no longer advertises.
test("applyReadModel also clears a withdrawn artifactsDir", () => {
  const withRoot = testHydrate({ evener: { artifactsDir: "/state/a/artifacts" } });
  const withdrawn = applyReadModel(withRoot, testHydrate({ evener: {} }));
  expect(withdrawn.artifactsDir).toBeUndefined();
});

test("hydrateThread clears artifactsDir when a snapshot omits it", () => {
  const withRoot = testHydrate({ evener: { artifactsDir: "/state/a/artifacts" } });
  expect(withRoot.artifactsDir).toBe("/state/a/artifacts");
  // A fresh snapshot for the same thread that no longer advertises a root.
  const wire = testThread({ evener: {} });
  const withdrawn = applyReadResponse(
    withRoot,
    {
      thread: wire,
      requestGeneration: 1,
    } as ThreadReadResponse,
    2000,
  );
  expect(withdrawn.artifactsDir).toBeUndefined();
});

// The scratch directory is snapshot state with the same withdraw rule as the
// artifacts directory: it must reach the model from a read, and a fresh read
// that withdraws it must clear it, not keep the previous one.
test("a read carries scratchDir into the model and a withdrawn root clears it", () => {
  expect(testHydrate({ evener: {} }).scratchDir).toBeUndefined();
  const withRoot = testHydrate({ evener: { scratchDir: "/tmp/evener-1000/scratch/a/a" } });
  expect(withRoot.scratchDir).toBe("/tmp/evener-1000/scratch/a/a");
  expect(applyReadModel(withRoot, testHydrate({ evener: {} })).scratchDir).toBeUndefined();
  const wire = testThread({ evener: {} });
  const withdrawn = applyReadResponse(
    withRoot,
    {
      thread: wire,
      requestGeneration: 1,
    } as ThreadReadResponse,
    2000,
  );
  expect(withdrawn.scratchDir).toBeUndefined();
});

// A bounded replacement read omits files the same way it omits images: the
// row says nothing about them, so the held metadata stays rather than
// disappearing from a turn the user already sent.
test("a bounded item replacement preserves the files the held row recorded", () => {
  const files = [{ name: "a.csv", mediaType: "text/csv", size: 3, sha: "abc", path: "/tmp/a.csv", marker: 1 }];
  const held: ItemModel = { id: "item_user", turnId: "turn_1", type: "user", text: "see [file 1]", files };
  const incoming: ItemModel = { id: "item_user", turnId: "turn_1", type: "user", text: "see [file 1]" };

  expect(mergeTranscriptItemVersioned(held, 1, incoming, 2).files).toEqual(files);
});

function itemIds(model: ThreadModel): string[] {
  return (model.history?.turns ?? model.turns).flatMap((turn) => turn.items.map((item) => item.id));
}

function itemById(model: ThreadModel, id: string): ItemModel {
  for (const turn of model.history?.turns ?? model.turns) {
    const item = turn.items.find((candidate) => candidate.id === id);
    if (item) return item;
  }
  throw new Error(`expected item ${id}`);
}

// Held history as an outline-serving daemon hands it over: a kept row, a
// live flush row every read re-delivers, and an older-history cursor.
function outlineDeltaModel(): ThreadModel {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        version: 1,
        itemsView: "fragment",
        items: [
          {
            id: "kept",
            turnId: "turn_1",
            type: "agentMessage",
            text: "kept",
            status: "completed",
            position: { entry: 1, item: 0 },
            version: 1,
          },
          {
            id: "flushed",
            turnId: "turn_1",
            type: "commandExecution",
            toolName: "communicate",
            status: "inProgress",
            ephemeralFlush: true,
            position: { entry: 2, item: 0 },
            version: 1,
          },
        ],
      },
    ],
  });
  return hydrateThread(
    {
      thread,
      bootGeneration: "",
      epoch: 2,
      snapshot: { incarnation: "inc-1", length: 2 },
      olderCursor: "before-5",
    },
    thread.evener.ref,
    1000,
  );
}

test("cleanup remembers a cleaned item list and preserves surviving item identities", () => {
  const keptA: ItemModel = { id: "a", turnId: "turn_1", type: "agentMessage", text: "a" };
  const keptB: ItemModel = { id: "b", turnId: "turn_1", type: "agentMessage", text: "b" };
  let cleanItemChecks = 0;
  for (const item of [keptA, keptB]) {
    Object.defineProperty(item, "ephemeralFlush", {
      configurable: true,
      get() {
        cleanItemChecks += 1;
        return undefined;
      },
    });
  }
  const turns: TurnModel[] = [
    {
      id: "turn_1",
      status: "completed",
      items: [keptA, { id: "temp", turnId: "turn_1", type: "commandExecution", text: "", ephemeralFlush: true }, keptB],
    },
    {
      id: "turn_2",
      status: "inProgress",
      items: [{ id: "only-temp", turnId: "turn_2", type: "commandExecution", text: "", ephemeralFlush: true }],
    },
  ];

  const cleaned = withoutEphemeralFlushRows(turns);
  expect(cleaned.map((turn) => turn.id)).toEqual(["turn_1"]);
  expect(cleaned[0]?.items[0]).toBe(keptA);
  expect(cleaned[0]?.items[1]).toBe(keptB);
  expect(cleanItemChecks).toBe(2);

  cleanItemChecks = 0;
  expect(withoutEphemeralFlushRows(cleaned)).toBe(cleaned);
  expect(cleanItemChecks).toBe(0);
});

test("an admitted delta keeps held rows and merges only its changes", () => {
  const held = outlineDeltaModel();
  const response = {
    ...historyRead(),
    epoch: 2,
    snapshot: { incarnation: "inc-1", length: 3 },
    thread: testThread(),
    deltaOnly: true,
    changes: {
      turns: [],
      items: [
        {
          id: "kept",
          turnId: "turn_1",
          type: "agentMessage",
          text: "kept-updated",
          position: { entry: 1, item: 0 },
          version: 2,
        },
      ],
    },
  } as ThreadReadResponse;
  const next = applyReadResponse(held, response, 2000);
  expect(itemIds(next)).toEqual(["kept"]);
  expect(itemById(next, "kept").text).toBe("kept-updated");
  expect(next.olderCursor).toBe("before-5");
  expect(olderFrontierOf(next)).toBe("before-5");
  expect(next.history?.length).toBe(3);
});

test("an admitted delta inserts rows recorded past the held snapshot", () => {
  const held = outlineDeltaModel();
  const response = {
    ...historyRead(),
    epoch: 2,
    snapshot: { incarnation: "inc-1", length: 4 },
    thread: testThread(),
    deltaOnly: true,
    changes: {
      turns: [{ id: "turn_2", status: "inProgress", itemsView: "fragment", version: 4 }],
      items: [
        {
          id: "appended",
          turnId: "turn_1",
          type: "agentMessage",
          text: "appended",
          position: { entry: 3, item: 0 },
          version: 3,
          bodyOmitted: true,
        },
        {
          id: "second-turn",
          turnId: "turn_2",
          type: "agentMessage",
          text: "second",
          position: { entry: 4, item: 0 },
          version: 4,
          bodyOmitted: true,
        },
      ],
    },
  } as ThreadReadResponse;
  const next = applyReadResponse(held, response, 2000);
  // The held row survives and the appended item and turn the delta named are
  // inserted after the loaded range.
  expect(itemIds(next)).toEqual(["kept", "appended", "second-turn"]);
  expect(next.olderCursor).toBe("before-5");
  expect(next.history?.length).toBe(4);
});

test("an admitted delta skips changes before the loaded range", () => {
  const thread = testThread({
    turns: [
      {
        id: "turn_1",
        status: "completed",
        version: 3,
        itemsView: "fragment",
        items: [
          {
            id: "kept",
            turnId: "turn_1",
            type: "agentMessage",
            text: "kept",
            status: "completed",
            position: { entry: 3, item: 0 },
            version: 3,
          },
        ],
      },
    ],
  });
  const held = hydrateThread(
    {
      thread,
      bootGeneration: "",
      epoch: 2,
      snapshot: { incarnation: "inc-1", length: 3 },
      olderCursor: "before-2",
    },
    thread.evener.ref,
    1000,
  );
  const response = {
    ...historyRead(),
    epoch: 2,
    snapshot: { incarnation: "inc-1", length: 5 },
    thread: testThread(),
    deltaOnly: true,
    changes: {
      turns: [],
      items: [
        {
          id: "unloaded",
          turnId: "turn_0",
          type: "agentMessage",
          text: "unloaded",
          position: { entry: 2, item: 0 },
          version: 4,
          bodyOmitted: true,
        },
        {
          id: "appended",
          turnId: "turn_1",
          type: "agentMessage",
          text: "appended",
          position: { entry: 4, item: 0 },
          version: 4,
          bodyOmitted: true,
        },
      ],
    },
  } as ThreadReadResponse;
  const next = applyReadResponse(held, response, 2000);
  // An update to a row the client never loaded would leave a hole below the
  // page it holds, so only the append joins the held window.
  expect(itemIds(next)).toEqual(["kept", "appended"]);
  expect(next.olderCursor).toBe("before-2");
});

// A delta names what changed since the held snapshot. The tab may have missed
// the live frame for a row created after that snapshot, so the client does
// not hold it yet; the delta is the only copy that will ever deliver it.
test("an admitted delta adds a changes item the held model does not have", () => {
  const held = outlineDeltaModel();
  const response = {
    ...historyRead(),
    epoch: 2,
    snapshot: { incarnation: "inc-1", length: 3 },
    thread: testThread(),
    deltaOnly: true,
    changes: {
      turns: [],
      items: [
        {
          id: "arrived",
          turnId: "turn_1",
          type: "agentMessage",
          text: "created after the held snapshot",
          position: { entry: 3, item: 0 },
          version: 3,
        },
      ],
    },
  } as ThreadReadResponse;
  const next = applyReadResponse(held, response, 2000);
  expect(itemIds(next)).toEqual(["kept", "arrived"]);
  expect(itemById(next, "arrived").text).toBe("created after the held snapshot");
});

test("applyReadModel adds a delta changes item the held model does not have", () => {
  const held = outlineDeltaModel();
  const changes: ThreadReadResponse["changes"] = {
    items: [
      {
        id: "arrived",
        turnId: "turn_1",
        type: "agentMessage",
        text: "created after the held snapshot",
        position: { entry: 3, item: 0 },
        version: 3,
      },
    ],
  };
  const fresh = hydrateThread(
    {
      ...historyRead(),
      epoch: 2,
      snapshot: { incarnation: "inc-1", length: 3 },
      thread: testThread(),
      deltaOnly: true,
      changes,
    } as ThreadReadResponse,
    "ref_t",
    2000,
  );
  const after = applyReadModel(held, fresh, changes, undefined, { deltaOnly: true });
  expect(after.turns[0]?.items.map((item) => item.id)).toEqual(["kept", "arrived"]);
});

test("a restarted daemon's newer boot applies even when its epoch restarts", () => {
  const boot7 = hydrateThread(
    {
      thread: testThread({ turns: [positionedFragmentTurn("turn_1", [["old", 1]])] }),
      bootGeneration: "7",
      epoch: 2,
      snapshot: { incarnation: "inc-7", length: 2 },
    },
    "ref_t",
    1000,
  );
  const restarted = applyReadResponse(
    boot7,
    {
      ...historyRead(),
      bootGeneration: "8",
      epoch: 0,
      snapshot: { incarnation: "inc-8", length: 1 },
      thread: testThread({ turns: [positionedFragmentTurn("turn_1", [["new", 1]])] }),
    },
    2000,
  );
  expect(restarted.history?.bootGeneration).toBe("8");
  expect(restarted.history?.epoch).toBe(0);
  expect(itemIds(restarted)).toEqual(["new"]);

  const late = {
    ...historyRead(),
    bootGeneration: "7",
    epoch: 1,
    snapshot: { incarnation: "inc-7", length: 2 },
    thread: testThread({ turns: [positionedFragmentTurn("turn_1", [["old", 1]])] }),
  } as ThreadReadResponse;
  expect(applyReadResponse(restarted, { ...late, deltaOnly: true }, 3000)).toBe(restarted);
  expect(applyReadResponse(restarted, { ...late, replacedHeldHistory: true }, 3000)).toBe(restarted);
});

test("a delta for another incarnation or a shorter snapshot is discarded", () => {
  const held = outlineDeltaModel();
  const response = {
    ...historyRead(),
    epoch: 2,
    snapshot: { incarnation: "inc-1", length: 3 },
    thread: testThread(),
    deltaOnly: true,
    changes: {
      turns: [],
      items: [
        {
          id: "kept",
          turnId: "turn_1",
          type: "agentMessage",
          text: "kept-updated",
          position: { entry: 1, item: 0 },
          version: 2,
        },
      ],
    },
  } as ThreadReadResponse;
  expect(applyReadResponse(held, { ...response, snapshot: { incarnation: "inc-2", length: 3 } }, 2000)).toBe(held);
  expect(applyReadResponse(held, { ...response, snapshot: { incarnation: "inc-1", length: 1 } }, 2000)).toBe(held);
});

test("replacedHeldHistory replaces even when the read identity is unchanged", () => {
  const held = outlineDeltaModel();
  const next = applyReadResponse(
    held,
    {
      ...historyRead(),
      epoch: 2,
      replacedHeldHistory: true,
      thread: testThread({ turns: [positionedFragmentTurn("turn_1", [["replacement", 1]])] }),
    },
    2000,
  );
  expect(itemIds(next)).toEqual(["replacement"]);
});

test("a saved fallback stays additive even when the read also replaced its window", () => {
  const held = outlineDeltaModel();
  const next = applyReadResponse(
    held,
    {
      ...historyRead(),
      servedFrom: "saved-index",
      fallbackReason: "live-read-failed",
      asOf: "2026-11-08T00:00:00Z",
      replacedHeldHistory: true,
      snapshot: { incarnation: "inc-2", length: 3 },
      thread: testThread({ turns: [positionedFragmentTurn("turn_2", [["fallback", 2]])] }),
    } as ThreadReadResponse,
    2000,
  );
  expect(itemIds(next)).toEqual(expect.arrayContaining(["kept", "fallback"]));
});

test("an equal-version real row upgrades an identity-only placeholder", () => {
  const heldItem = markItemIdentityOnly(
    markItemTextOmitted({ id: "row", turnId: "turn_1", type: "agentMessage", text: "" }),
  );
  const incoming: ItemModel = { id: "row", turnId: "turn_1", type: "agentMessage", text: "body", version: 1 };
  expect(mergeTranscriptItemVersioned(heldItem, 1, incoming, 1, false)).toMatchObject({ text: "body" });
  expect(mergeTranscriptItemVersioned(heldItem, 1, incoming, 1)).toMatchObject({ text: "body" });
});

test("an equal-version omitted outline row upgrades an identity-only placeholder", () => {
  const heldItem = markItemIdentityOnly(
    markItemTextOmitted({ id: "row", turnId: "turn_1", type: "agentMessage", text: "" }),
  );
  const incoming: ItemModel = {
    id: "row",
    turnId: "turn_1",
    type: "agentMessage",
    text: "preview",
    bodyOmitted: true,
    version: 1,
  };
  const merged = mergeTranscriptItemVersioned(heldItem, 1, incoming, 1, false);
  expect(itemIsIdentityOnly(merged)).toBe(false);
  expect(merged).toMatchObject({ text: "preview", bodyOmitted: true });
});

test("an observed outline read upgrades an equal-version identity-only row and a full read restores its body", () => {
  const rowTurn = (text: string, outline: boolean): Turn => ({
    id: "turn_1",
    status: "completed",
    version: 1,
    itemsView: "fragment",
    items: [
      {
        id: "row",
        turnId: "turn_1",
        type: "agentMessage",
        text,
        version: 1,
        position: { entry: 1, item: 0 },
        ...(outline ? { bodyOmitted: true } : {}),
      },
    ],
  });
  const read = {
    ...historyRead(),
    thread: testThread({ turns: [rowTurn("body", false)] }),
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
  } as ThreadReadResponse;
  const held = pruneBackgroundHistoryBodies(hydrateThread(read, "ref_t", 1000));
  expect(itemById(held, "row").text).toBe("");

  const outline = {
    ...read,
    thread: testThread({ turns: [rowTurn("preview", true)] }),
  } as ThreadReadResponse;
  // Any real outline row is strictly richer than a bodyless placeholder; the
  // full-body read that follows still restores the body itself.
  expect(itemById(applyReadResponse(held, outline, 2000), "row").text).toBe("preview");
  const full = {
    ...read,
    thread: testThread({ turns: [rowTurn("body", false)] }),
  } as ThreadReadResponse;
  expect(itemById(applyReadResponse(held, full, 3000), "row").text).toBe("body");
});

test("an observed full read replaces an equal-version held outline row", () => {
  const rowTurn = (text: string, outline: boolean): Turn => ({
    id: "turn_1",
    status: "completed",
    version: 1,
    itemsView: "fragment",
    items: [
      {
        id: "row",
        turnId: "turn_1",
        type: "agentMessage",
        text,
        version: 1,
        position: { entry: 1, item: 0 },
        ...(outline ? { bodyOmitted: true } : {}),
      },
    ],
  });
  const outline = {
    ...historyRead(),
    thread: testThread({ turns: [rowTurn("preview", true)] }),
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
  } as ThreadReadResponse;
  const held = hydrateThread(outline, "ref_t", 1000);
  expect(itemById(held, "row").text).toBe("preview");

  const full = {
    ...outline,
    thread: testThread({ turns: [rowTurn("body", false)] }),
  } as ThreadReadResponse;
  const merged = applyReadResponse(held, full, 2000);
  expect(itemById(merged, "row").text).toBe("body");
  expect(itemById(merged, "row").bodyOmitted).toBeUndefined();
});

test("an equal-version outline refresh never replaces a held full row", () => {
  const rowTurn = (text: string, outline: boolean): Turn => ({
    id: "turn_1",
    status: "completed",
    version: 1,
    itemsView: "fragment",
    items: [
      {
        id: "row",
        turnId: "turn_1",
        type: "agentMessage",
        text,
        version: 1,
        position: { entry: 1, item: 0 },
        ...(outline ? { bodyOmitted: true } : {}),
      },
    ],
  });
  const full = {
    ...historyRead(),
    thread: testThread({ turns: [rowTurn("body", false)] }),
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
  } as ThreadReadResponse;
  const held = hydrateThread(full, "ref_t", 1000);
  const outline = {
    ...full,
    thread: testThread({ turns: [rowTurn("preview", true)] }),
  } as ThreadReadResponse;
  const merged = applyReadResponse(held, outline, 2000);
  expect(itemById(merged, "row").text).toBe("body");
  expect(itemById(merged, "row").bodyOmitted).toBeUndefined();
});

test("an observed outline page upgrades an equal-version identity-only row", () => {
  const rowTurn = (text: string, outline: boolean): Turn => ({
    id: "turn_1",
    status: "completed",
    version: 1,
    itemsView: "fragment",
    items: [
      {
        id: "row",
        turnId: "turn_1",
        type: "agentMessage",
        text,
        version: 1,
        position: { entry: 1, item: 0 },
        ...(outline ? { bodyOmitted: true } : {}),
      },
    ],
  });
  const read = {
    ...historyRead(),
    thread: testThread({ turns: [rowTurn("body", false)] }),
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
  } as ThreadReadResponse;
  const held = pruneBackgroundHistoryBodies(hydrateThread(read, "ref_t", 1000));
  const page = {
    data: [rowTurn("preview", true)],
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    nextCursor: "older",
    servedFrom: "live-daemon",
    instanceId: "daemon",
    asOf: "2026-11-08T00:00:00Z",
  } as ThreadHistoryTurnsListResponse;
  expect(itemById(mergeOlderItemPage(held, page), "row").text).toBe("preview");
});

test("withDisplay never projects identity-only placeholder rows onto displayed turns", () => {
  const model = hydrateThread(historyRead(), "ref_t", 1000);
  const placeholder = markItemIdentityOnly(
    markItemTextOmitted({ id: "placeholder", turnId: "turn_1", type: "agentMessage", text: "" }),
  );
  const real: ItemModel = { id: "real", turnId: "turn_1", type: "agentMessage", text: "hello" };
  const turn: TurnModel = { id: "turn_1", status: "completed", items: [placeholder, real] };
  const history = { ...model.history!, turns: [turn] };

  const shown = withDisplay(model, history, {});
  expect(shown.turns.flatMap((displayTurn) => displayTurn.items).map((item) => item.id)).toEqual(["real"]);
  expect(itemIsIdentityOnly(shown.history?.turns[0]?.items[0] ?? real)).toBe(true);

  const overlay: Record<string, OverlayItem> = {
    "stream:1": {
      key: "stream:1",
      kind: "stream",
      turnId: "turn_1",
      streamId: "1",
      item: { id: "live", turnId: "turn_1", type: "agentMessage", text: "live reply" },
    },
  };
  const shownWithOverlay = withDisplay(model, history, overlay);
  const displayedIds = shownWithOverlay.turns.flatMap((displayTurn) => displayTurn.items).map((item) => item.id);
  expect(displayedIds).toContain("real");
  expect(displayedIds).toContain("live");
  expect(displayedIds).not.toContain("placeholder");

  // The displayed turn must be the exact object buildDisplayTurn registered, or
  // a streaming delta cannot find its overlay source and re-derives the whole
  // projection instead of rebuilding just that turn.
  const overlayTurn = shownWithOverlay.turns.find((displayTurn) => displayTurn.id === "turn_1");
  expect(overlayTurn && displayTurnSources.get(overlayTurn)?.overlay.map((item) => item.key)).toEqual(["stream:1"]);
  const streamed = applyNotification(
    shownWithOverlay,
    {
      method: "overlay/delta",
      params: { threadId: "thr_t", ref: "ref_t", key: "stream:1", field: "text", delta: "!" },
    },
    1005,
  );
  expect(streamed.turns.flatMap((displayTurn) => displayTurn.items).find((item) => item.id === "live")?.text).toBe(
    "live reply!",
  );
});

test("a running code cell's live phase reaches the displayed item without replacing another tool's raw", () => {
  const model = hydrateThread(historyRead(), "ref_t", 1000);
  const recordedCode: ItemModel = {
    id: "code",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    transcriptKey: "k_code",
    raw: { code_call: { phases: [{ phase: "done" }] } },
  };
  const recordedSettled: ItemModel = {
    ...recordedCode,
    id: "settled",
    transcriptKey: "k_settled",
    completedAtEntry: 7,
  };
  const recordedShell: ItemModel = {
    id: "shell",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "shell",
    transcriptKey: "k_shell",
    raw: { tool_state: { exit_code: 0 } },
  };
  const turn: TurnModel = {
    id: "turn_1",
    status: "inProgress",
    items: [recordedCode, recordedSettled, recordedShell],
  };
  const history = { ...model.history!, turns: [turn] };

  const liveRaw = { code_call: { outer_call_id: "c_code", phases: [{ phase: "scan" }] } };
  const toolOverlay = (historyKey: string, toolName: string): OverlayItem => ({
    key: `tool:${historyKey}`,
    kind: "tool",
    turnId: "turn_1",
    historyKey,
    item: {
      id: historyKey,
      turnId: "turn_1",
      type: "commandExecution",
      toolName,
      status: "inProgress",
      raw: liveRaw,
    },
  });
  const overlay: Record<string, OverlayItem> = {
    "tool:k_code": toolOverlay("k_code", "run_code"),
    "tool:k_settled": toolOverlay("k_settled", "run_code"),
    "tool:k_shell": toolOverlay("k_shell", "shell"),
  };

  const items = withDisplay(model, history, overlay).turns.find((displayTurn) => displayTurn.id === "turn_1")!.items;
  const shown = (id: string) => items.find((item) => item.id === id)!;
  // The live code call takes the overlay's raw: that is where its phase is.
  expect(shown("code").raw).toEqual(liveRaw);
  // A recorded call that has a results entry is already settled: its recorded
  // raw stays.
  expect(shown("settled").raw).toEqual(recordedCode.raw);
  // Another tool's row keeps its recorded evidence even when a code overlay
  // item happens to carry the same history key shape.
  expect(shown("shell").raw).toEqual(recordedShell.raw);
});

test("a higher-version stripped row never grafts the held full body", () => {
  const full: ItemModel = {
    id: "read",
    turnId: "turn_1",
    type: "commandExecution",
    toolName: "read_file",
    text: "full text",
    argumentsJSON: '{"file_path":"agent/tree.go"}',
    output: "full output",
    version: 3,
  };
  const stripped: ItemModel = {
    id: "read",
    turnId: "turn_1",
    type: "commandExecution",
    toolName: "read_file",
    text: "preview",
    bodyOmitted: true,
    outlineMeta: { summaryTarget: "agent/tree.go" },
    version: 4,
  };
  const merged = mergeTranscriptItemVersioned(full, 3, stripped, 4);
  expect(merged.text).toBe("preview");
  expect(merged.argumentsJSON).toBeUndefined();
  expect(merged.output).toBeUndefined();
});

test("authoritative mutation ids include the changes payload", () => {
  const response = {
    thread: testThread(),
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    changes: {
      turns: [
        {
          id: "turn_1",
          status: "completed",
          itemsView: "fragment",
          items: [
            {
              id: "turn-item",
              turnId: "turn_1",
              type: "agentMessage",
              text: "turn item",
              clientMutationId: "m-turn-item",
            },
          ],
        },
      ],
      items: [{ id: "item", turnId: "turn_1", type: "agentMessage", text: "item", clientMutationId: "m-item" }],
    },
  } as ThreadReadResponse;
  expect([...collectAuthoritativeMutationIds(response)].sort()).toEqual(["m-item", "m-turn-item"]);
});

test("history serving decoding accepts the delta and replacement flags", () => {
  const response = {
    ...historyRead(),
    servedFrom: "live-daemon",
    asOf: "2026-11-08T00:00:00Z",
    deltaOnly: true,
    replacedHeldHistory: true,
  };
  expect(decodeHistoryServingResponse(response, false)).toBe(response);
});

// A held model with one older page and a known continuation cursor: the
// content a delta must preserve and a replacement must drop.
function heldWithOlderPage(): ThreadModel {
  return hydrateThread(
    {
      thread: testThread({ turns: [positionedFragmentTurn("older-turn", [["older-page", 5]])] }),
      bootGeneration: "",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 10 },
      olderCursor: "older-cursor",
    },
    "ref_t",
    1000,
  );
}

function deltaRead(overrides: Partial<ThreadReadResponse> = {}): ThreadReadResponse {
  return {
    thread: testThread(),
    bootGeneration: "",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 12 },
    deltaOnly: true,
    ...overrides,
  } as ThreadReadResponse;
}

test("applyReadModel discards a delta whose snapshot no longer matches the held incarnation", () => {
  const held = heldWithOlderPage();
  const fresh = hydrateThread(
    deltaRead({
      snapshot: { incarnation: "inc-2", length: 12 },
      changes: {
        items: [{ id: "older-page", turnId: "older-turn", type: "agentMessage", text: "changed" }],
      },
    }),
    "ref_t",
    2000,
  );
  const after = applyReadModel(held, fresh, undefined, undefined, { deltaOnly: true });
  expect(after).toBe(held);
  expect(after.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["older-page"]);
  expect(after.history?.incarnation).toBe("inc-1");
  expect(after.history?.length).toBe(10);
});

test("applyReadModel replaces held history when the read reports replacedHeldHistory", () => {
  const held = heldWithOlderPage();
  const fresh = hydrateThread(
    {
      thread: testThread({ turns: [positionedFragmentTurn("replacement-turn", [["replacement-page", 1]])] }),
      bootGeneration: "",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 2 },
      replacedHeldHistory: true,
    },
    "ref_t",
    2000,
  );
  const after = applyReadModel(held, fresh, undefined, undefined, { replacedHeldHistory: true });
  expect(after.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["replacement-page"]);
  expect(after.history?.length).toBe(2);
  const stale = hydrateThread(
    {
      thread: testThread({ turns: [positionedFragmentTurn("replacement-turn", [["replacement-page", 1]])] }),
      bootGeneration: "",
      epoch: 0,
      snapshot: { incarnation: "inc-1", length: 2 },
      replacedHeldHistory: true,
    },
    "ref_t",
    3000,
  );
  expect(applyReadModel(held, stale, undefined, undefined, { replacedHeldHistory: true })).toBe(held);
});

test("applyReadModel preserves held turns and older cursor through an empty delta", () => {
  const held = heldWithOlderPage();
  const fresh = hydrateThread(deltaRead(), "ref_t", 2000);
  const after = applyReadModel(held, fresh, undefined, undefined, { deltaOnly: true });
  expect(after.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["older-page"]);
  expect(after.olderCursor).toBe("older-cursor");
  expect(after.history?.length).toBe(12);
  expect(after.history?.incarnation).toBe("inc-1");
});

test("applyReadModel merges delta changes into held rows without dropping earlier turns", () => {
  const held = heldWithOlderPage();
  const changes: ThreadReadResponse["changes"] = {
    items: [
      {
        id: "older-page",
        turnId: "older-turn",
        type: "agentMessage",
        text: "changed",
        version: 2,
        position: { entry: 5, item: 0 },
      },
    ],
  };
  const fresh = hydrateThread(deltaRead({ changes }), "ref_t", 2000);
  const after = applyReadModel(held, fresh, changes, undefined, { deltaOnly: true });
  expect(after.turns).toHaveLength(1);
  expect(after.turns[0]?.items.map((item) => [item.id, item.text])).toEqual([["older-page", "changed"]]);
  expect(after.olderCursor).toBe("older-cursor");
});

test("applyNotification history/updated advances history.length monotonically", () => {
  const initial = hydrateThread(
    {
      ...historyRead(),
      thread: testThread({ turns: [positionedFragmentTurn("turn_1", [["item_1", 1]], { version: 1 })] }),
      snapshot: { incarnation: "inc-1", length: 10 },
    },
    "ref_t",
    1000,
  );
  expect(initial.history?.length).toBe(10);

  const withNewItem = applyHistory(
    initial,
    {
      snapshot: { incarnation: "inc-1", length: 25 },
      items: [
        {
          id: "item_2",
          turnId: "turn_1",
          type: "agentMessage",
          text: "next",
          position: { entry: 2, item: 0 },
          version: 2,
        },
      ],
    },
    1001,
  );
  expect(withNewItem.history?.length).toBe(25);
  expect(withNewItem.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual(["item_1", "item_2"]);

  const lengthOnly = applyHistory(withNewItem, { snapshot: { incarnation: "inc-1", length: 30 }, items: [] }, 1002);
  expect(lengthOnly.history?.length).toBe(30);
  expect(lengthOnly.history?.turns).toBe(withNewItem.history?.turns);
  expect(lengthOnly.turns).toBe(withNewItem.turns);

  const shorterNoOp = applyHistory(lengthOnly, { snapshot: { incarnation: "inc-1", length: 20 }, items: [] }, 1003);
  expect(shorterNoOp.history?.length).toBe(30);
  expect(shorterNoOp.history).toBe(lengthOnly.history);

  const shorterWithItem = applyHistory(
    lengthOnly,
    {
      snapshot: { incarnation: "inc-1", length: 20 },
      items: [
        {
          id: "item_late",
          turnId: "turn_1",
          type: "agentMessage",
          text: "late",
          position: { entry: 3, item: 0 },
          version: 3,
        },
      ],
    },
    1004,
  );
  expect(shorterWithItem.history?.length).toBe(30);
  expect(shorterWithItem.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual([
    "item_1",
    "item_2",
    "item_late",
  ]);
});

test("current transcript checkpoints preserve the tool inventory", () => {
  const tools = [
    { name: "read_file", source: "core" },
    { name: "linear__search", source: "mcp:linear" },
  ];
  const model = testHydrateV6({ evener: { diagnostics: { tools } } });
  const checkpoint = currentTranscriptState(model);
  expect(checkpoint).toBeDefined();
  const encoded = JSON.parse(JSON.stringify(checkpoint));
  expect(decodeCurrentTranscriptState(encoded)?.fields.diagnostics?.tools).toEqual(tools);
  expect(
    decodeCurrentTranscriptState({
      ...encoded,
      fields: { ...encoded.fields, diagnostics: { tools: [{ name: 7, source: "core" }] } },
    }),
  ).toBeUndefined();
});

test("live history/updated preserves the latest-window readLength watermark for older backfill pages", () => {
  const initial = hydrateThread(
    {
      ...historyRead("cursor-initial"),
      thread: testThread({ turns: [positionedFragmentTurn("turn_latest", [["latest", 90]], { version: 90 })] }),
      snapshot: { incarnation: "inc-1", length: 500 },
    },
    "ref_t",
    1000,
  );
  expect(initial.history?.length).toBe(500);
  expect(initial.history?.readLength).toBeUndefined();

  const live = applyHistory(
    initial,
    {
      snapshot: { incarnation: "inc-1", length: 600 },
      items: [
        {
          id: "live_item",
          turnId: "turn_latest",
          type: "agentMessage",
          text: "live",
          position: { entry: 91, item: 0 },
          version: 91,
        },
      ],
    },
    1001,
  );
  expect(live.history?.length).toBe(600);
  expect(live.history?.readLength).toBe(500);

  // Current-state checkpoint round-trips a live model carrying readLength.
  const checkpoint = currentTranscriptState(live);
  expect(checkpoint).toBeDefined();
  const encoded = JSON.parse(JSON.stringify(checkpoint));
  expect(decodeCurrentTranscriptState(encoded)?.history.readLength).toBe(500);
  expect(
    decodeCurrentTranscriptState({ ...encoded, history: { ...encoded.history, readLength: 601 } }),
  ).toBeUndefined();

  // (a) A prefetched or in-flight page cut at the earlier read length (500)
  // merges instead of being discarded, preserves history.length 600, prepends
  // its older turn, and advances olderCursor.
  const withPrefetchedPage = mergeOlderItemPage(live, {
    ...normalHistoryPage(500, [positionedFragmentTurn("turn_older", [["older_500", 50]], { version: 50 })]),
    nextCursor: "cursor-older",
  });
  expect(withPrefetchedPage.history?.length).toBe(600);
  expect(withPrefetchedPage.history?.readLength).toBe(500);
  expect(withPrefetchedPage.olderCursor).toBe("cursor-older");
  expect(withPrefetchedPage.turns.flatMap((turn) => turn.items).map((item) => item.id)).toEqual([
    "older_500",
    "latest",
    "live_item",
  ]);

  // (b) A genuinely older page from before the latest-window read (400 < 500)
  // is still discarded.
  const staleBeforeRead = mergeOlderItemPage(withPrefetchedPage, {
    ...normalHistoryPage(400, [positionedFragmentTurn("turn_stale", [["stale_400", 40]], { version: 40 })]),
    nextCursor: "cursor-stale",
  });
  expect(staleBeforeRead).toBe(withPrefetchedPage);
  expect(staleBeforeRead.olderCursor).toBe("cursor-older");

  // A saved-index fallback read retains readLength so prefetched pages at 500
  // still merge after fallback recovery.
  const fallbackRead = {
    ...historyRead(),
    thread: testThread({ turns: [positionedFragmentTurn("turn_latest", [["latest", 90]], { version: 90 })] }),
    snapshot: { incarnation: "saved-inc", length: 450 },
    servedFrom: "saved-index",
    fallbackReason: "live-read-failed",
    asOf: "2026-11-08T00:00:01Z",
  };
  const fallbackIssued = issueLatestWindowRead(withPrefetchedPage);
  const afterFallback = applyReadResponse(
    fallbackIssued.model,
    { ...fallbackRead, requestGeneration: fallbackIssued.requestGeneration },
    1002,
  );
  expect(afterFallback.history?.length).toBe(600);
  expect(afterFallback.history?.readLength).toBe(500);

  const afterFallbackModel = applyReadModel(withPrefetchedPage, hydrateThread(fallbackRead, "ref_t", 1002));
  expect(afterFallbackModel.history?.length).toBe(600);
  expect(afterFallbackModel.history?.readLength).toBe(500);
  const afterFreshModel = applyReadModel(
    afterFallbackModel,
    hydrateThread({ ...historyRead("cursor-700"), snapshot: { incarnation: "inc-1", length: 700 } }, "ref_t", 1003),
  );
  expect(afterFreshModel.history?.length).toBe(700);
  expect(afterFreshModel.history?.readLength).toBeUndefined();

  // (c) After a fresh latest-window read at length 700, readLength resets so a
  // stale page at length 500 is discarded while a page at length 700 merges.
  const freshIssued = issueLatestWindowRead(afterFallback);
  const afterFreshRead = applyReadResponse(
    freshIssued.model,
    {
      ...historyRead("cursor-700"),
      thread: testThread({ turns: [positionedFragmentTurn("turn_latest", [["latest", 90]], { version: 90 })] }),
      snapshot: { incarnation: "inc-1", length: 700 },
      requestGeneration: freshIssued.requestGeneration,
    },
    1003,
  );
  expect(afterFreshRead.history?.length).toBe(700);
  expect(afterFreshRead.history?.readLength).toBeUndefined();

  const staleAfterFresh = mergeOlderItemPage(afterFreshRead, {
    ...normalHistoryPage(500, [positionedFragmentTurn("turn_stale_500", [["stale_500", 30]], { version: 30 })]),
    nextCursor: "cursor-stale-500",
  });
  expect(staleAfterFresh).toBe(afterFreshRead);

  const mergedAt700 = mergeOlderItemPage(afterFreshRead, {
    ...normalHistoryPage(700, [positionedFragmentTurn("turn_700", [["older_700", 20]], { version: 20 })]),
    nextCursor: "cursor-after-700",
  });
  expect(mergedAt700.olderCursor).toBe("cursor-after-700");
  expect(mergedAt700.turns.flatMap((turn) => turn.items).map((item) => item.id)).toContain("older_700");
});
