import { expect, test } from "vitest";
import { decodeHistoryServingResponse } from "./historyServing";
import type { ItemModel, ThreadModel, TurnModel } from "./model";
import { applyNotification } from "./reducer";
import { applyHistory, positionedFragmentTurn, testHydrateV6, testThread } from "./testing/reducerTestKit";
import { currentTranscriptState, decodeCurrentTranscriptState } from "./transcriptCache";
import {
  applyReadModel,
  applyReadResponse,
  collectAuthoritativeMutationIds,
  displayTurnSources,
  hydrateThread,
  issueLatestWindowRead,
  mergeOlderItemPage,
  mergeTranscriptItemVersioned,
  olderFrontierOf,
  pruneBackgroundHistoryBodies,
  withDisplay,
  withoutEphemeralFlushRows,
} from "./transcriptHistory";
import { itemIsIdentityOnly, markItemIdentityOnly, markItemTextOmitted } from "./transcriptItems";
import type { OverlayItem, ThreadHistoryTurnsListResponse, ThreadReadResponse, Turn } from "./types.gen";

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
