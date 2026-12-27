import { expect, test } from "vitest";
import type { ItemModel, TurnModel } from "./model";
import { itemAt, turnAt } from "./testing/modelAccessors";
import {
  fragmentTurn,
  hydrateWithShaImage,
  positionedFragmentTurn,
  SHA_IMAGE,
  testHydrate,
  testHydrateOlder,
  toolModelTurn,
  toolWireTurn,
  wireTurn,
} from "./testing/reducerTestKit";
import { mergeOlderItemPage, prependOlderTurns } from "./transcriptHistory";
import type { ThreadItem, ThreadTurnsListResponse, Turn } from "./types.gen";

function countIdentityReadsForMerge(count: number, includeTool: boolean): number {
  let reads = 0;
  const items = Array.from({ length: count }, (_, index) => {
    const item: ItemModel = {
      id: `message-${index}`,
      turnId: "fresh",
      type: "agentMessage",
      text: "",
    };
    Object.defineProperty(item, "id", {
      configurable: true,
      enumerable: true,
      get: () => {
        reads += 1;
        return `message-${index}`;
      },
    });
    return item;
  });
  if (includeTool) {
    items.push(
      {
        id: "item_tool_0_0",
        turnId: "fresh",
        type: "commandExecution",
        text: "",
        callId: "cost-call",
      },
      {
        id: "item_tool_result_1_0",
        turnId: "fresh",
        type: "commandExecution",
        text: "",
        callId: "cost-call",
        output: "done",
        status: "completed",
      },
    );
  }
  const model = testHydrate();
  model.turns = [{ id: "fresh", status: "completed", items }];
  mergeOlderItemPage(model, { data: [] });
  return reads;
}

function countActiveToolCandidateReads(callCount: number): { reads: number; items: ItemModel[] } {
  let reads = 0;
  const charged = (id: string, overrides: Partial<ItemModel>): ItemModel => {
    const item: ItemModel = {
      id,
      turnId: "fresh",
      type: "commandExecution",
      text: "",
      toolName: "shell",
      ...overrides,
    };
    Object.defineProperty(item, "id", {
      configurable: true,
      enumerable: true,
      get: () => {
        reads += 1;
        return id;
      },
    });
    return item;
  };
  const items: ItemModel[] = [];
  for (let index = 0; index < callCount; index += 1) {
    const callId = `cost-active-${index}`;
    // The call carries a provisional output of its own; the result below
    // supersedes it (fresh results precede fresh calls in preferredToolField),
    // so the merged item's output is a real field-precedence assertion, not
    // just a filled-in blank.
    items.push(charged(`item_tool_${index}_0`, { callId, output: `call-output-${index}` }));
    items.push(charged(`item_tool_result_${index}_0`, { callId, output: `output-${index}`, status: "completed" }));
  }
  const model = testHydrate();
  model.turns = [{ id: "fresh", status: "completed", items }];
  const merged = mergeOlderItemPage(model, { data: [] });
  return { reads, items: merged.turns.flatMap((turn) => turn.items) };
}

test("a sha+bytes image with no known session keeps the data-URI (unknown-session fallback)", () => {
  // Blank wire ids name no fetchable route (imageSessionRoute undefined keeps
  // the branch dark), so the same sha+bytes payload that resolves to a route
  // above resolves to the usable bytes here instead of a broken src.
  const model = hydrateWithShaImage({});
  const wireModel = { ...model, imageSessionId: "", threadId: "" };
  const page: ThreadTurnsListResponse = {
    data: [
      wireTurn("turn_0", [
        {
          type: "userMessage",
          id: "item_paged",
          turnId: "turn_0",
          text: "older",
          status: "completed",
          images: [
            {
              type: "image",
              name: "photo.png",
              mediaType: "image/png",
              data: "iVBORw0KGgo=",
              metadata: { sha: SHA_IMAGE },
            },
          ],
        },
      ]),
    ],
    nextCursor: undefined,
  };
  const paged = mergeOlderItemPage(wireModel, page);
  expect(itemAt(turnAt(paged, 0), 0).images).toEqual([
    { src: "data:image/png;base64,iVBORw0KGgo=", name: "photo.png", path: undefined },
  ]);
});

test("prependOlderTurns keeps order and advances olderCursor", () => {
  const model = testHydrateOlder({ turns: [wireTurn("turn_2", [])] });

  const resp: ThreadTurnsListResponse = {
    data: [wireTurn("turn_0", []), wireTurn("turn_1", [])],
    nextCursor: "cursor_0",
  };
  const result = prependOlderTurns(model, resp);

  expect(result.turns.map((t) => t.id)).toEqual(["turn_0", "turn_1", "turn_2"]);
  expect(result.olderCursor).toBe("cursor_0");
  expect(result.olderFrontier).toBe("cursor_0");
});

test("a page that names no successor cursor names the frontier exhausted", () => {
  const model = testHydrateOlder({ turns: [wireTurn("turn_2", [])] });

  const result = prependOlderTurns(model, { data: [], nextCursor: undefined } as unknown as ThreadTurnsListResponse);

  expect(result.olderCursor).toBeUndefined();
  expect(result.olderFrontier).toBe("none");
});

// ThreadTurnsListResponse.data is typed as a required Turn[], but that's a
// TS-side promise, not a wire guarantee - mirrors the same defense
// hydrateThread/wireToTurnModel already apply to thread.turns/turn.items
// (both `?? []`). A response missing `data` entirely (the Go zero value for
// a nil slice marshals as JSON `null`, not `[]`) must not crash and must
// behave as "an empty page" rather than losing the turns already in model.
test("prependOlderTurns tolerates a wire-nullable data array (treats it as an empty page)", () => {
  const model = testHydrateOlder({ turns: [wireTurn("turn_2", [])] });

  const resp = { nextCursor: "cursor_0" } as unknown as ThreadTurnsListResponse;
  const result = prependOlderTurns(model, resp);

  expect(result.turns.map((t) => t.id)).toEqual(["turn_2"]);
  expect(result.olderCursor).toBe("cursor_0");
});

test("mergeOlderItemPage keeps a fresh completed call ahead of an older standalone result", () => {
  const model = testHydrate({
    turns: [
      toolWireTurn("fresh-call", "item_tool_1_0", "call_A", {
        output: "fresh output",
        status: "completed",
        completedAt: 20,
      }),
    ],
  });

  const merged = mergeOlderItemPage(model, {
    data: [toolWireTurn("old-result", "item_tool_result_0_0", "call_A", { output: "old output", completedAt: 10 })],
  });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call_A");

  expect(item).toMatchObject({
    id: "item_tool_1_0",
    output: "fresh output",
    status: "completed",
    completedAt: new Date(20).toISOString(),
  });
});

test("mergeOlderItemPage fills absent fresh call fields from an older result without replacing fresh status", () => {
  const model = testHydrate({
    turns: [toolWireTurn("fresh-call", "item_tool_1_0", "call_B", { status: "inProgress", startedAt: 20 })],
  });

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("old-result", "item_tool_result_0_0", "call_B", {
        output: "older output",
        status: "completed",
        completedAt: 10,
        exitCode: 3,
      }),
    ],
  });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call_B");

  expect(item).toMatchObject({
    output: "older output",
    status: "inProgress",
    completedAt: new Date(10).toISOString(),
    exitCode: 3,
  });
});

test("mergeOlderItemPage lets a fresh result settle an older call", () => {
  const model = testHydrate({
    turns: [
      toolWireTurn("fresh-result", "item_tool_result_2_0", "call_C", {
        output: "fresh result",
        status: "completed",
        completedAt: 20,
      }),
    ],
  });

  const merged = mergeOlderItemPage(model, {
    data: [toolWireTurn("old-call", "item_tool_1_0", "call_C", { status: "inProgress", startedAt: 10 })],
  });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call_C");

  expect(item).toMatchObject({
    id: "item_tool_1_0",
    output: "fresh result",
    status: "completed",
    completedAt: new Date(20).toISOString(),
    startedAt: new Date(10).toISOString(),
  });
});

test("mergeOlderItemPage prefers the fresh result even when an older result is visited later", () => {
  const model = testHydrate();
  model.turns = [
    toolModelTurn("fresh-call", { id: "item_tool_1_0", callId: "call_D", status: "inProgress" }),
    toolModelTurn("fresh-result", {
      id: "item_tool_result_2_0",
      callId: "call_D",
      output: "fresh result",
      status: "completed",
      completedAt: new Date(20).toISOString(),
    }),
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("old-result", "item_tool_result_3_0", "call_D", {
        output: "old result",
        status: "completed",
        completedAt: 10,
      }),
    ],
  });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call_D");

  expect(item).toMatchObject({ output: "fresh result", completedAt: new Date(20).toISOString() });
});

test("mergeOlderItemPage preserves an older empty metadata turn beside an unrelated result", () => {
  const model = testHydrate({
    turns: [toolWireTurn("fresh-result", "item_tool_result_2_0", "unrelated-call", { output: "fresh" })],
  });

  const merged = mergeOlderItemPage(model, {
    data: [
      wireTurn("older-empty", [], {
        startedAt: 10,
        completedAt: 20,
        durationMs: 10,
        usage: { inputTokens: 3 },
        cost: "0.03",
        error: { message: "older turn error" },
      }),
    ],
  });

  expect(merged.turns.map((turn) => turn.id)).toEqual(["older-empty", "fresh-result"]);
  expect(merged.turns[0]).toMatchObject({
    startedAt: new Date(10).toISOString(),
    completedAt: new Date(20).toISOString(),
    durationMs: 10,
    usage: { inputTokens: 3 },
    cost: "0.03",
    error: { message: "older turn error" },
  });
});

test("mergeOlderItemPage preserves a fresh empty metadata turn beside an unrelated older result", () => {
  const model = testHydrate({
    turns: [
      wireTurn("fresh-empty", [], {
        startedAt: 30,
        completedAt: 40,
        durationMs: 10,
        usage: { outputTokens: 4 },
        cost: "0.04",
        error: { message: "fresh turn error" },
      }),
    ],
  });

  const merged = mergeOlderItemPage(model, {
    data: [toolWireTurn("older-result", "item_tool_result_0_0", "unrelated-call", { output: "old" })],
  });

  expect(merged.turns.map((turn) => turn.id)).toEqual(["older-result", "fresh-empty"]);
  expect(merged.turns[1]).toMatchObject({
    startedAt: new Date(30).toISOString(),
    completedAt: new Date(40).toISOString(),
    durationMs: 10,
    usage: { outputTokens: 4 },
    cost: "0.04",
    error: { message: "fresh turn error" },
  });
});

test("mergeOlderItemPage preserves metadata on a consumed result-only turn", () => {
  const model = testHydrate({
    turns: [toolWireTurn("fresh-call", "item_tool_1_0", "call-with-metadata", { status: "inProgress" })],
  });

  const merged = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "older-result",
        [
          {
            id: "item_tool_result_0_0",
            turnId: "older-result",
            type: "commandExecution",
            toolName: "shell",
            callId: "call-with-metadata",
            output: "old result",
            status: "completed",
          },
        ],
        {
          startedAt: 50,
          completedAt: 60,
          durationMs: 10,
          usage: { inputTokens: 5 },
          cost: "0.05",
          error: { message: "consumed turn error" },
        },
      ),
    ],
  });

  expect(merged.turns.map((turn) => turn.id)).toEqual(["older-result", "fresh-call"]);
  expect(merged.turns[0]).toMatchObject({
    items: [],
    startedAt: new Date(50).toISOString(),
    completedAt: new Date(60).toISOString(),
    durationMs: 10,
    usage: { inputTokens: 5 },
    cost: "0.05",
    error: { message: "consumed turn error" },
  });
  expect(merged.turns[1]?.items[0]).toMatchObject({
    id: "item_tool_1_0",
    callId: "call-with-metadata",
    toolName: "shell",
    output: "old result",
    status: "inProgress",
  });
});

test("mergeOlderItemPage drops a metadata-free consumed result-only turn", () => {
  const model = testHydrate({
    turns: [toolWireTurn("fresh-call", "item_tool_1_0", "call-without-metadata", { status: "inProgress" })],
  });

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("older-result", "item_tool_result_0_0", "call-without-metadata", {
        output: "old result",
        status: "completed",
      }),
    ],
  });

  expect(merged.turns.map((turn) => turn.id)).toEqual(["fresh-call"]);
});

test("mergeOlderItemPage preserves same-source call/result folding", () => {
  const merged = mergeOlderItemPage(testHydrate(), {
    data: [
      toolWireTurn("old-call", "item_tool_1_0", "call_E", { status: "inProgress", startedAt: 10 }),
      toolWireTurn("old-result", "item_tool_result_2_0", "call_E", {
        output: "same-source result",
        status: "completed",
        completedAt: 20,
      }),
    ],
  });

  const items = merged.turns.flatMap((turn) => turn.items).filter((item) => item.callId === "call_E");
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({
    id: "item_tool_1_0",
    output: "same-source result",
    status: "completed",
    completedAt: new Date(20).toISOString(),
  });
});

test("mergeOlderItemPage keeps the last same-source result in traversal order", () => {
  const merged = mergeOlderItemPage(testHydrate(), {
    data: [
      toolWireTurn("old-call", "item_tool_1_0", "call_F", { status: "inProgress", startedAt: 10 }),
      toolWireTurn("old-result-one", "item_tool_result_2_0", "call_F", {
        output: "first result",
        status: "completed",
        completedAt: 20,
      }),
      toolWireTurn("old-result-two", "item_tool_result_3_0", "call_F", {
        output: "last result",
        status: "completed",
        completedAt: 30,
      }),
    ],
  });

  const items = merged.turns.flatMap((turn) => turn.items).filter((item) => item.callId === "call_F");
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({ output: "last result", completedAt: new Date(30).toISOString() });
});

test("mergeOlderItemPage does not promote fields inherited by a fresh result fragment", () => {
  const model = testHydrate();
  model.turns = [
    toolModelTurn("turn-provenance", {
      id: "item_tool_1_0",
      callId: "call-provenance",
      output: "fresh call output",
      status: "completed",
    }),
    toolModelTurn("turn-provenance", {
      id: "item_tool_result_2_0",
      callId: "call-provenance",
      status: "completed",
    }),
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("turn-provenance", "item_tool_result_2_0", "call-provenance", {
        output: "older result output",
        status: "completed",
      }),
    ],
  });

  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call-provenance");
  expect(item).toMatchObject({ id: "item_tool_1_0", output: "fresh call output" });
});

test("mergeOlderItemPage preserves older fields through a transitive result alias", () => {
  const model = testHydrate();
  const freshCall = toolModelTurn("fresh-turn", {
    id: "item_tool_0_0",
    callId: "call-alias",
    position: { entry: 1, item: 0 },
  });
  const freshResultA = toolModelTurn("fresh-turn", {
    id: "item_tool_result_a",
    callId: "call-alias",
    transcriptKey: "result-key",
    position: { entry: 1, item: 1 },
  });
  const freshResultB = toolModelTurn("fresh-turn", {
    id: "item_tool_result_b",
    callId: "call-alias",
    transcriptKey: "result-key",
    position: { entry: 1, item: 2 },
  });
  model.turns = [
    {
      id: "fresh-turn",
      status: "completed",
      items: [freshCall.items[0]!, freshResultA.items[0]!, freshResultB.items[0]!],
    },
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("older-result", "item_tool_result_a", "call-alias", {
        output: "older output",
        transcriptKey: undefined,
        status: "completed",
        position: { entry: 1, item: 1 },
      }),
    ],
  });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call-alias");

  expect(item).toMatchObject({ id: "item_tool_0_0", output: "older output" });
});

type CallRoutingRow = {
  name: string;
  freshTurns?: Turn[];
  modelTurns?: TurnModel[];
  olderTurns: Turn[];
  expectedItemCount?: number;
  expected: { id: string; output: string };
};

const callRoutingRows: CallRoutingRow[] = [
  {
    name: "mergeOlderItemPage routes a fresh result with an omitted callId through its resolved item",
    freshTurns: [
      toolWireTurn("fresh-call", "item_tool_0_0", "call-routing"),
      toolWireTurn("fresh-result", "item_tool_result_1_0", "call-routing", {
        callId: undefined,
        output: "fresh output",
        status: "completed",
      }),
    ],
    olderTurns: [
      toolWireTurn("older-result", "item_tool_result_1_0", "call-routing", {
        output: "older output",
        status: "completed",
      }),
    ],
    expectedItemCount: 1,
    expected: { id: "item_tool_0_0", output: "fresh output" },
  },
  {
    name: "mergeOlderItemPage routes a fresh call with an omitted callId through its resolved item",
    freshTurns: [
      toolWireTurn("fresh-call", "item_tool_0_0", "call-routing", { callId: undefined, output: "fresh output" }),
    ],
    olderTurns: [
      toolWireTurn("older-call", "item_tool_0_0", "call-routing"),
      toolWireTurn("older-result", "item_tool_result_1_0", "call-routing", {
        output: "older output",
        status: "completed",
      }),
    ],
    expected: { id: "item_tool_0_0", output: "fresh output" },
  },
  {
    name: "mergeOlderItemPage routes an older fallback with an omitted callId through its resolved item",
    modelTurns: [
      toolModelTurn("fresh-turn", { id: "item_tool_0_0", callId: "call-routing" }),
      toolModelTurn("fresh-result", { id: "item_tool_result_1_0", callId: "call-routing" }),
    ],
    olderTurns: [
      toolWireTurn("older-result", "item_tool_result_1_0", "call-routing", {
        callId: undefined,
        output: "older output",
        status: "completed",
      }),
    ],
    expected: { id: "item_tool_0_0", output: "older output" },
  },
];

test.each(callRoutingRows)("$name", (row) => {
  const model = row.freshTurns ? testHydrate({ turns: row.freshTurns }) : testHydrate();
  if (row.modelTurns) model.turns = row.modelTurns;

  const merged = mergeOlderItemPage(model, { data: row.olderTurns });
  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call-routing");

  if (row.expectedItemCount !== undefined) {
    expect(merged.turns.flatMap((turn) => turn.items)).toHaveLength(row.expectedItemCount);
  }
  expect(item).toMatchObject(row.expected);
});

test("mergeOlderItemPage keeps no-tool provenance work linear as history grows", () => {
  const smaller = countIdentityReadsForMerge(8, false);
  const larger = countIdentityReadsForMerge(16, false);
  expect(larger).toBeLessThanOrEqual(smaller * 3 + 16);
});

test("mergeOlderItemPage keeps one-call provenance work linear as history grows", () => {
  const smaller = countIdentityReadsForMerge(20, true);
  const larger = countIdentityReadsForMerge(40, true);
  expect(larger).toBeLessThanOrEqual(smaller * 3 + 40);
});

// The sibling guards above instrument ordinary (agentMessage) item ids, so they
// pin only work done BEFORE the `if (!item.callId) continue` guard: a regression
// that scans the active call/result candidates themselves — the work after that
// guard — never touches an ordinary item's id and would be invisible to them.
// This fixture grows the active candidate set (N then 2N genuine call/result
// pairs, the shape the live path produces) with every call and result id
// instrumented, so a superlinear scan of those candidates shows up as a
// superlinear read count.
//
// Measured on the linear collector: 20 active calls -> 180 reads, 40 -> 360
// (9 reads per call: exactly 2x work for 2x the candidates). The pre-#1982
// quadratic candidate collector (9747f949) measured 1820 -> 6840 on this same
// fixture (3.76x). The 3x + 40 bound below therefore fails the quadratic scan
// by a wide margin while leaving a linear collector ~1.5x of headroom; it is
// deterministic, with no elapsed-time threshold.
test("mergeOlderItemPage keeps growing active tool-call candidates linear, folding each result", () => {
  const smaller = countActiveToolCandidateReads(20);
  const larger = countActiveToolCandidateReads(40);

  // The counter must actually observe candidate identity reads, not zero.
  expect(smaller.reads).toBeGreaterThan(0);

  // The fold is real, so the count above is taken over a merge that did the
  // provenance work: one surviving item per call, each carrying its RESULT's
  // output (precedence over the call's own) and status, and no standalone
  // result left behind.
  expect(larger.items).toHaveLength(40);
  expect(larger.items.some((item) => item.id.startsWith("item_tool_result_"))).toBe(false);
  for (const item of larger.items) {
    expect(item.callId).toBeDefined();
    expect(item.output).toBe(`output-${item.callId?.slice("cost-active-".length)}`);
    expect(item.status).toBe("completed");
  }

  expect(larger.reads).toBeLessThanOrEqual(smaller.reads * 3 + 40);
});

test("mergeOlderItemPage preserves older fallback fields across distinct result fragments", () => {
  const model = testHydrate();
  model.turns = [
    toolModelTurn("turn-fallback", { id: "item_tool_1_0", callId: "call-fallback" }),
    toolModelTurn("turn-fallback", { id: "item_tool_result_2_0", callId: "call-fallback" }),
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("turn-fallback", "item_tool_result_0_0", "call-fallback", {
        output: "older output",
        error: "older error",
        prevalOnly: false,
        exitCode: 0,
        completedAt: 10,
        status: "completed",
        outputImages: [{ source: "test", url: "older-image" }],
        raw: { source: "older" },
      }),
    ],
  });

  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === "call-fallback");
  expect(item).toMatchObject({
    output: "older output",
    error: "older error",
    prevalOnly: false,
    exitCode: 0,
    completedAt: new Date(10).toISOString(),
    status: "completed",
    outputImages: [{ src: "older-image" }],
    raw: { source: "older" },
  });
});

type FreshFieldPrecedenceRow = {
  name: string;
  turnId: string;
  callId: string;
  freshItemId: string;
  freshStatus: string;
  olderItemId: string;
  olderStatus: string;
  expected: Record<string, unknown>;
};

const freshFieldPrecedenceRows: FreshFieldPrecedenceRow[] = [
  {
    name: "mergeOlderItemPage keeps every defined fresh call field ahead of an older result",
    turnId: "turn-fields-call",
    callId: "call-fields-call",
    freshItemId: "item_tool_1_0",
    freshStatus: "inProgress",
    olderItemId: "item_tool_result_0_0",
    olderStatus: "completed",
    expected: {
      output: "fresh output",
      error: "fresh error",
      prevalOnly: true,
      exitCode: 7,
      completedAt: new Date(20).toISOString(),
      status: "inProgress",
      outputImages: [{ src: "fresh-image" }],
      raw: { source: "fresh" },
    },
  },
  {
    name: "mergeOlderItemPage keeps every defined fresh result field ahead of an older call",
    turnId: "turn-fields-result",
    callId: "call-fields-result",
    freshItemId: "item_tool_result_2_0",
    freshStatus: "completed",
    olderItemId: "item_tool_1_0",
    olderStatus: "inProgress",
    expected: {
      id: "item_tool_1_0",
      output: "fresh output",
      error: "fresh error",
      prevalOnly: true,
      exitCode: 7,
      completedAt: new Date(20).toISOString(),
      status: "completed",
      outputImages: [{ src: "fresh-image" }],
      raw: { source: "fresh" },
    },
  },
];

test.each(freshFieldPrecedenceRows)("$name", (row) => {
  const model = testHydrate();
  model.turns = [
    toolModelTurn(row.turnId, {
      id: row.freshItemId,
      callId: row.callId,
      output: "fresh output",
      error: "fresh error",
      prevalOnly: true,
      exitCode: 7,
      completedAt: new Date(20).toISOString(),
      status: row.freshStatus,
      outputImages: [{ src: "fresh-image" }],
      raw: { source: "fresh" },
    }),
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn(row.turnId, row.olderItemId, row.callId, {
        output: "older output",
        error: "older error",
        prevalOnly: false,
        exitCode: 3,
        completedAt: 10,
        status: row.olderStatus,
        outputImages: [{ source: "test", url: "older-image" }],
        raw: { source: "older" },
      }),
    ],
  });

  const item = merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === row.callId);
  expect(item).toMatchObject(row.expected);
});

test("mergeOlderItemPage combines duplicate fresh result fragments without older fills", () => {
  const model = testHydrate();
  model.turns = [
    toolModelTurn("turn-duplicate-fresh", { id: "item_tool_1_0", callId: "call-duplicate-fresh" }),
    toolModelTurn("turn-duplicate-fresh", {
      id: "item_tool_result_2_0",
      callId: "call-duplicate-fresh",
      output: "fresh output",
    }),
    toolModelTurn("turn-duplicate-fresh", {
      id: "item_tool_result_2_0",
      callId: "call-duplicate-fresh",
      error: "fresh error",
    }),
  ];

  const merged = mergeOlderItemPage(model, {
    data: [
      toolWireTurn("turn-duplicate-fresh", "item_tool_result_0_0", "call-duplicate-fresh", {
        output: "older output",
        error: "older error",
        raw: { source: "older" },
      }),
    ],
  });

  const item = merged.turns
    .flatMap((turn) => turn.items)
    .find((candidate) => candidate.callId === "call-duplicate-fresh");
  expect(item).toMatchObject({ output: "fresh output", error: "fresh error", raw: { source: "older" } });
});

type TraversalOrderRow = {
  name: string;
  freshTurns?: TurnModel[];
  page: Turn[];
  findCallId?: string;
  expected: { id: string; output: string };
};

const traversalOrderRows: TraversalOrderRow[] = [
  {
    name: "mergeOlderItemPage keeps normalized same-source result traversal for older fragments",
    page: [
      toolWireTurn("turn-order-old", "item_tool_1_0", "call-order-old", { position: { entry: 1, item: 0 } }),
      toolWireTurn("turn-order-old", "item_tool_result_3_0", "call-order-old", {
        position: { entry: 1, item: 2 },
        output: "later",
      }),
      toolWireTurn("turn-order-old", "item_tool_result_2_0", "call-order-old", {
        position: { entry: 1, item: 1 },
        output: "earlier",
      }),
    ],
    expected: { id: "item_tool_1_0", output: "later" },
  },
  {
    name: "mergeOlderItemPage keeps normalized fresh-only result traversal on an empty page",
    freshTurns: [
      toolModelTurn("turn-order-fresh", {
        id: "item_tool_1_0",
        callId: "call-order-fresh",
        position: { entry: 1, item: 0 },
      }),
      toolModelTurn("turn-order-fresh", {
        id: "item_tool_result_3_0",
        callId: "call-order-fresh",
        position: { entry: 1, item: 2 },
        output: "later",
      }),
      toolModelTurn("turn-order-fresh", {
        id: "item_tool_result_2_0",
        callId: "call-order-fresh",
        position: { entry: 1, item: 1 },
        output: "earlier",
      }),
    ],
    page: [],
    expected: { id: "item_tool_1_0", output: "later" },
  },
  {
    name: "mergeOlderItemPage keeps normalized fresh traversal when an older bridge joins fragments",
    freshTurns: [
      toolModelTurn("fresh-call", {
        id: "item_tool_1_0",
        callId: "call-order-bridge",
        position: { entry: 1, item: 0 },
      }),
      toolModelTurn("fresh-late", {
        id: "item_tool_result_3_0",
        callId: "call-order-bridge",
        position: { entry: 1, item: 2 },
        output: "later",
      }),
      toolModelTurn("fresh-early", {
        id: "item_tool_result_2_0",
        callId: "call-order-bridge",
        position: { entry: 1, item: 1 },
        output: "earlier",
      }),
    ],
    page: [
      wireTurn("old-bridge", [
        {
          id: "item_tool_1_0",
          turnId: "old-bridge",
          type: "commandExecution",
          callId: "call-order-bridge",
          position: { entry: 1, item: 0 },
        },
        {
          id: "item_tool_result_3_0",
          turnId: "old-bridge",
          type: "commandExecution",
          callId: "call-order-bridge",
          position: { entry: 1, item: 2 },
          output: "older late",
        },
        {
          id: "item_tool_result_2_0",
          turnId: "old-bridge",
          type: "commandExecution",
          callId: "call-order-bridge",
          position: { entry: 1, item: 1 },
          output: "older early",
        },
      ]),
    ],
    findCallId: "call-order-bridge",
    expected: { id: "item_tool_1_0", output: "later" },
  },
];

test.each(traversalOrderRows)("$name", (row) => {
  const model = testHydrate();
  if (row.freshTurns) model.turns = row.freshTurns;
  const merged = mergeOlderItemPage(model, { data: row.page });
  const item = row.findCallId
    ? merged.turns.flatMap((turn) => turn.items).find((candidate) => candidate.callId === row.findCallId)
    : merged.turns[0]?.items[0];
  expect(item).toMatchObject(row.expected);
});

test("mergeOlderItemPage coalesces every transitively overlapping fragment", () => {
  const model = testHydrate({
    turns: [
      fragmentTurn("fresh-x", ["x"]),
      fragmentTurn("fresh-w", ["w"]),
      fragmentTurn("fresh-zw", ["z", "w"]),
      fragmentTurn("fresh-yz", ["y", "z"]),
      fragmentTurn("fresh-xy", ["x", "y"]),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      fragmentTurn("old-xp", ["x", "p"]),
      fragmentTurn("old-y", ["y"]),
      fragmentTurn("old-z", ["z"]),
      fragmentTurn("old-w", ["w"]),
    ],
    nextCursor: "cursor_0",
  });

  expect(result.turns).toHaveLength(1);
  expect(result.turns[0]?.items.map((item) => item.id)).toEqual(["x", "p", "y", "z", "w"]);
  expect(new Set(result.turns[0]?.items.map((item) => item.id))).toHaveLength(5);
  expect(result.olderCursor).toBe("cursor_0");
});

test("mergeOlderItemPage coalesces overlapping fresh fragments without an older match", () => {
  const model = testHydrate({
    turns: [
      fragmentTurn("fresh-a", ["x"]),
      fragmentTurn("fresh-b", ["y"]),
      fragmentTurn("fresh-c", ["x"], { usage: { inputTokens: 2 } }),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [fragmentTurn("old-z", ["z"])],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["old-z", "fresh-c", "fresh-b"]);
  expect(result.turns[1]?.items.map((item) => item.id)).toEqual(["x"]);
  expect(result.turns[1]?.usage).toEqual({ inputTokens: 2 });
});

test("mergeOlderItemPage applies fresh fields after coalescing a fragment chain", () => {
  const model = testHydrate({
    turns: [
      fragmentTurn("fresh-x", ["x"], { usage: { inputTokens: 2 } }),
      fragmentTurn("fresh-xy", ["x", "y"], { usage: { inputTokens: 3 } }),
      fragmentTurn("fresh-y", ["y"], { usage: { inputTokens: 4 } }),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [fragmentTurn("old-x", ["x"], { usage: { inputTokens: 1 } }), fragmentTurn("old-y", ["y"])],
  });

  expect(result.turns).toHaveLength(1);
  expect(result.turns[0]).toMatchObject({ id: "fresh-y", usage: { inputTokens: 4 } });
  expect(result.turns[0]?.items.map((item) => item.id).sort()).toEqual(["x", "y"]);
});

test("mergeOlderItemPage places a positioned retained run inside fresh anchors", () => {
  const model = testHydrate({
    turns: [
      positionedFragmentTurn("fresh-a", [["a", 1]]),
      positionedFragmentTurn("fresh-d", [["d", 3]]),
      positionedFragmentTurn("fresh-c", [["c", 4]]),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-a", [["a", 1]]),
      positionedFragmentTurn("old-b", [["b", 2]]),
      positionedFragmentTurn("old-c", [["c", 4]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-a", "old-b", "fresh-d", "fresh-c"]);
});

test("mergeOlderItemPage preserves retained prefix and suffix runs", () => {
  const model = testHydrate({
    turns: [positionedFragmentTurn("fresh-a", [["a", 1]]), positionedFragmentTurn("fresh-c", [["c", 4]])],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-p", [["p", 0]]),
      positionedFragmentTurn("old-a", [["a", 1]]),
      positionedFragmentTurn("old-b", [["b", 2]]),
      positionedFragmentTurn("old-c", [["c", 4]]),
      positionedFragmentTurn("old-s", [["s", 5]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["old-p", "fresh-a", "old-b", "fresh-c", "old-s"]);
});

test("mergeOlderItemPage preserves fresh prefix and suffix around a retained run", () => {
  const model = testHydrate({
    turns: [
      positionedFragmentTurn("fresh-x", [["x", 0]]),
      positionedFragmentTurn("fresh-a", [["a", 1]]),
      positionedFragmentTurn("fresh-c", [["c", 4]]),
      positionedFragmentTurn("fresh-y", [["y", 5]]),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-a", [["a", 1]]),
      positionedFragmentTurn("old-b", [["b", 2]]),
      positionedFragmentTurn("old-c", [["c", 4]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-x", "fresh-a", "old-b", "fresh-c", "fresh-y"]);
});

test("mergeOlderItemPage retains a warning-only run after a collapsed anchor", () => {
  const model = testHydrate({
    turns: [fragmentTurn("fresh-f", ["a", "c"])],
  });
  const warning = wireTurn(
    "old-b",
    [
      {
        id: "warning-b",
        turnId: "old-b",
        type: "warning" as const,
        text: "live warning",
        status: "completed" as const,
      },
    ],
    { itemsView: "fragment" },
  );

  const result = mergeOlderItemPage(model, {
    data: [positionedFragmentTurn("old-a", [["a", 1]]), warning, positionedFragmentTurn("old-c", [["c", 3]])],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-f", "old-b"]);
  expect(result.turns.filter((turn) => turn.id === "old-b")).toHaveLength(1);
  expect(result.turns[1]?.items).toMatchObject([{ id: "warning-b", type: "warning" }]);
});

test("mergeOlderItemPage places an unpositioned warning run with its next positioned turn", () => {
  const model = testHydrate({
    turns: [
      positionedFragmentTurn("fresh-a", [["a", 1]]),
      positionedFragmentTurn("fresh-d", [["d", 3]]),
      positionedFragmentTurn("fresh-c", [["c", 4]]),
    ],
  });
  const warning = wireTurn(
    "old-warning",
    [
      {
        id: "warning-item",
        turnId: "old-warning",
        type: "warning" as const,
        text: "retained warning",
        status: "completed" as const,
      },
    ],
    { itemsView: "fragment" },
  );

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-a", [["a", 1]]),
      warning,
      positionedFragmentTurn("old-b", [["b", 2]]),
      positionedFragmentTurn("old-c", [["c", 4]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-a", "old-warning", "old-b", "fresh-d", "fresh-c"]);
});

test.each([
  { gap: "prefix", freshEntry: 1 },
  { gap: "prefix", freshEntry: 3 },
  { gap: "interior", freshEntry: 1 },
  { gap: "interior", freshEntry: 3 },
  { gap: "suffix", freshEntry: 1 },
  { gap: "suffix", freshEntry: 3 },
])(
  "mergeOlderItemPage honors positions past a fresh announcement in a $gap gap at $freshEntry",
  ({ gap, freshEntry }) => {
    const before = gap === "prefix" ? [] : [positionedFragmentTurn("fresh-a", [["a", 0]])];
    const after = gap === "suffix" ? [] : [positionedFragmentTurn("fresh-c", [["c", 4]])];
    const model = testHydrate({
      turns: [...before, positionedFragmentTurn("fresh-d", [["d", freshEntry]]), ...after],
    });
    model.turns.splice(before.length, 0, {
      id: "announcement",
      status: "completed",
      items: [{ id: "u", turnId: "announcement", type: "systemMessage", text: "notice", status: "completed" }],
    });
    const freshIds = model.turns.map((turn) => turn.id);
    const result = mergeOlderItemPage(model, {
      data: [...before, positionedFragmentTurn("old-b", [["b", 2]]), ...after],
    });
    const turnIds = result.turns.map((turn) => turn.id);
    const itemIds = result.turns.flatMap((turn) => turn.items.map((item) => item.id));

    expect(turnIds.filter((id) => freshIds.includes(id))).toEqual(freshIds);
    expect(turnIds.filter((id) => !freshIds.includes(id))).toEqual(["old-b"]);
    expect(itemIds.sort()).toEqual([
      ...(gap === "prefix" ? [] : ["a"]),
      "b",
      ...(gap === "suffix" ? [] : ["c"]),
      "d",
      "u",
    ]);
    if (before.length > 0) expect(turnIds.indexOf("fresh-a")).toBeLessThan(turnIds.indexOf("old-b"));
    if (after.length > 0) expect(turnIds.indexOf("old-b")).toBeLessThan(turnIds.indexOf("fresh-c"));
    if (freshEntry < 2) expect(turnIds.indexOf("fresh-d")).toBeLessThan(turnIds.indexOf("old-b"));
    else expect(turnIds.indexOf("old-b")).toBeLessThan(turnIds.indexOf("fresh-d"));
  },
);

test("mergeOlderItemPage keeps retained turns ordered across interleaved collapsed anchors", () => {
  const model = testHydrate({
    turns: [
      positionedFragmentTurn("fresh-ac", [
        ["a", 1],
        ["c", 4],
      ]),
      positionedFragmentTurn("fresh-bd", [
        ["b", 2],
        ["d", 6],
      ]),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-a", [["a", 1]]),
      positionedFragmentTurn("old-b", [["b", 2]]),
      positionedFragmentTurn("old-x", [["x", 3]]),
      positionedFragmentTurn("old-c", [["c", 4]]),
      positionedFragmentTurn("old-y", [["y", 5]]),
      positionedFragmentTurn("old-d", [["d", 6]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-ac", "fresh-bd", "old-x", "old-y"]);
});

test("mergeOlderItemPage uses the earliest compatible successor anchor", () => {
  const model = testHydrate({
    turns: [
      positionedFragmentTurn("fresh-a", [["a", 1]]),
      positionedFragmentTurn("fresh-b", [["b", 4]]),
      positionedFragmentTurn("fresh-c", [["c", 3]]),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      positionedFragmentTurn("old-a", [["a", 1]]),
      positionedFragmentTurn("old-x", [["x", 2]]),
      positionedFragmentTurn("old-c", [["c", 3]]),
      positionedFragmentTurn("old-b", [["b", 4]]),
    ],
  });

  expect(result.turns.map((turn) => turn.id)).toEqual(["fresh-a", "old-x", "fresh-b", "fresh-c"]);
});

test("mergeOlderItemPage merges shared turns and transcript items in position order with current precedence", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn("live-turn", [
        {
          id: "live-k1",
          transcriptKey: "k1",
          position: { entry: 2, item: 1 },
          turnId: "live-turn",
          type: "agentMessage",
          text: "new text",
          status: "completed",
        },
        {
          id: "live-k2",
          transcriptKey: "k2",
          position: { entry: 3, item: 1 },
          turnId: "live-turn",
          type: "agentMessage",
          text: "current-only",
          status: "completed",
        },
      ]),
    ],
  });
  const current = model.turns[0];
  if (!current) throw new Error("expected current turn");
  const currentItem = current.items[0];
  if (!currentItem) throw new Error("expected current item");
  currentItem.observedStartedAt = "1970-01-01T00:00:01.001Z";
  currentItem.observedCompletedAt = "1970-01-01T00:00:01.002Z";
  currentItem.reasoningSummaries = [["kept reasoning"]];
  currentItem.outputImages = [{ src: "new-image" }];

  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "historical-turn",
        [
          {
            id: "old-k0",
            transcriptKey: "k0",
            position: { entry: 1, item: 1 },
            turnId: "historical-turn",
            type: "agentMessage",
            text: "older-only",
            status: "completed",
          },
          {
            id: "old-k1",
            transcriptKey: "k1",
            position: { entry: 2, item: 1 },
            turnId: "historical-turn",
            type: "agentMessage",
            text: "old duplicate",
            argumentsJson: "old arguments",
            outputImages: [{ url: "old-image", source: "old-source" }],
            status: "inProgress",
          },
        ],
        { status: "inProgress" },
      ),
    ],
    nextCursor: "cursor_0",
  });

  expect(result.turns).toHaveLength(1);
  expect(result.turns[0]?.items.map((item) => item.transcriptKey)).toEqual(["k0", "k1", "k2"]);
  expect(result.turns[0]?.items.filter((item) => item.transcriptKey === "k1")).toHaveLength(1);
  expect(result.turns[0]?.items[1]).toMatchObject({
    id: "live-k1",
    text: "new text",
    argumentsJSON: "old arguments",
    observedStartedAt: "1970-01-01T00:00:01.001Z",
    observedCompletedAt: "1970-01-01T00:00:01.002Z",
    reasoningSummaries: [["kept reasoning"]],
    outputImages: [{ src: "new-image" }],
    status: "completed",
  });
  expect(result.olderCursor).toBe("cursor_0");
});

test("mergeOlderItemPage preserves older settled payload and usage when the current same-key fragment omits them", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "current-item",
            transcriptKey: "shared-key",
            position: { entry: 4, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "newer text wins",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "older-item",
            transcriptKey: "shared-key",
            position: { entry: 4, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "older text",
            output: "older output",
            error: "older error",
            exitCode: 3,
            completedAt: 2,
            status: "completed",
          },
        ],
        { usage: { inputTokens: 11, outputTokens: 7, totalTokens: 18 }, itemsView: "fragment" },
      ),
    ],
  });

  expect(result.turns[0]?.usage).toEqual({ inputTokens: 11, outputTokens: 7, totalTokens: 18 });
  expect(result.turns[0]?.items[0]).toMatchObject({
    id: "current-item",
    text: "newer text wins",
    output: "older output",
    error: "older error",
    exitCode: 3,
    completedAt: "1970-01-01T00:00:00.002Z",
    status: "completed",
  });
});

test.each([
  ["omitted text falls back to the older settled text", undefined, "settled text"],
  ["explicit empty text remains empty", "", ""],
  ["explicit nonempty text remains the newer text", "newer text", "newer text"],
])("mergeOlderItemPage preserves same-key text presence semantics: %s", (_case, newerText, expectedText) => {
  const model = testHydrate({
    turns: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "newer-item",
            transcriptKey: "shared-key",
            position: { entry: 2, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            ...(newerText === undefined ? {} : { text: newerText }),
            status: "completed",
          },
          {
            id: "newer-after",
            transcriptKey: "after-key",
            position: { entry: 2, item: 1 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "after",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });

  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn("shared-turn", [
        {
          id: "settled-item",
          transcriptKey: "shared-key",
          position: { entry: 2, item: 0 },
          turnId: "shared-turn",
          type: "agentMessage",
          text: "settled text",
          output: "settled output",
          status: "completed",
        },
      ]),
    ],
    nextCursor: "cursor_0",
  });

  expect(result.turns[0]?.items.map((item) => item.transcriptKey)).toEqual(["shared-key", "after-key"]);
  expect(result.turns[0]?.items[0]).toMatchObject({
    id: "newer-item",
    text: expectedText,
    output: "settled output",
    position: { entry: 2, item: 0 },
  });
  expect(result.olderCursor).toBe("cursor_0");
});

test("mergeOlderItemPage keeps omitted text absent across repeated same-key merges", () => {
  const model = testHydrate({
    turns: [
      wireTurn(
        "shared-turn",
        [{ id: "newer-item", transcriptKey: "shared-key", turnId: "shared-turn", type: "agentMessage" }],
        { itemsView: "fragment" },
      ),
    ],
  });
  const page = {
    data: [
      wireTurn("shared-turn", [
        {
          id: "settled-item",
          transcriptKey: "shared-key",
          turnId: "shared-turn",
          type: "agentMessage" as const,
          text: "settled text",
          status: "completed" as const,
        },
      ]),
    ],
    nextCursor: "cursor_0",
  };

  const first = mergeOlderItemPage(model, page);
  const second = mergeOlderItemPage(first, page);

  expect(first.turns[0]?.items[0]?.text).toBe("settled text");
  expect(second.turns[0]?.items[0]?.text).toBe("settled text");
  expect(second.turns[0]?.items).toHaveLength(1);
});

test("an even older omitted fragment does not erase an older provided text", () => {
  const model = testHydrate({
    turns: [
      wireTurn(
        "shared-turn",
        [{ id: "newer-item", transcriptKey: "shared-key", turnId: "shared-turn", type: "agentMessage" }],
        { itemsView: "fragment" },
      ),
    ],
  });
  const provided = mergeOlderItemPage(model, {
    data: [
      wireTurn("shared-turn", [
        {
          id: "provided-item",
          transcriptKey: "shared-key",
          turnId: "shared-turn",
          type: "agentMessage",
          text: "A",
        },
      ]),
    ],
  });
  const result = mergeOlderItemPage(provided, {
    data: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "omitted-item",
            transcriptKey: "shared-key",
            turnId: "shared-turn",
            type: "agentMessage",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });

  expect(result.turns[0]?.items[0]?.text).toBe("A");
});

test("mergeOlderItemPage retains the older status when an equal-rank newer item omits status", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "newer-item",
            transcriptKey: "shared-key",
            position: { entry: 4, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "newer text without status",
          },
        ],
        { itemsView: "fragment", status: "inProgress" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "older-item",
            transcriptKey: "shared-key",
            position: { entry: 4, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "older text",
            status: "inProgress",
          },
        ],
        { itemsView: "fragment", status: "inProgress" },
      ),
    ],
  });

  expect(result.turns[0]?.items[0]).toMatchObject({ text: "newer text without status", status: "inProgress" });
});

type IdentityPrecedenceRow = {
  name: string;
  newerItem: ThreadItem;
  olderItem: ThreadItem;
  expected: Record<string, unknown>;
};

const identityPrecedenceRows: IdentityPrecedenceRow[] = [
  {
    name: "mergeOlderItemPage retains older identity when a newer matching item omits it",
    newerItem: {
      id: "same-id",
      transcriptKey: "",
      turnId: "shared-turn",
      type: "agentMessage",
      text: "newer unkeyed",
    },
    olderItem: {
      id: "same-id",
      transcriptKey: "older-key",
      position: { entry: 1, item: 0 },
      turnId: "shared-turn",
      type: "agentMessage",
      text: "older keyed",
    },
    expected: {
      id: "same-id",
      text: "newer unkeyed",
      transcriptKey: "older-key",
      position: { entry: 1, item: 0 },
    },
  },
  {
    name: "mergeOlderItemPage lets newer defined identity replace older identity",
    newerItem: {
      id: "same-id",
      transcriptKey: "newer-key",
      position: { entry: 2, item: 0 },
      turnId: "shared-turn",
      type: "agentMessage",
      text: "newer keyed",
    },
    olderItem: {
      id: "same-id",
      turnId: "shared-turn",
      type: "agentMessage",
      text: "older unkeyed",
    },
    expected: {
      transcriptKey: "newer-key",
      position: { entry: 2, item: 0 },
      text: "newer keyed",
    },
  },
];

test.each(identityPrecedenceRows)("$name", (row) => {
  const model = testHydrateOlder({
    turns: [wireTurn("shared-turn", [row.newerItem], { itemsView: "fragment" })],
  });
  const result = mergeOlderItemPage(model, {
    data: [wireTurn("shared-turn", [row.olderItem], { itemsView: "fragment" })],
  });
  expect(result.turns[0]?.items).toHaveLength(1);
  expect(result.turns[0]?.items[0]).toMatchObject(row.expected);
});

type ConflictingKeyRow = {
  name: string;
  olderCursor: boolean;
  freshTurns: Turn[];
  pageTurns: Turn[];
  expectedTurns?: Array<{ usage: Turn["usage"]; keys: Array<string | undefined> }>;
  expectedAlias?: { id: string; text: string };
  expectedKeys?: Array<Array<string | undefined>>;
  expectedTurnCount?: number;
  expectedFoldedIds?: string[];
  expectedKeptIds?: string[];
};

const conflictingKeyRows: ConflictingKeyRow[] = [
  // A keyless alias matches a keyed item by id, so a live keyless fragment
  // sharing an item id with two historical fragments whose supplied transcript
  // keys differ would match BOTH — and the coalescing group merge would bridge
  // the two recorded turns into one, combining their items and turn payloads,
  // even though the two keyed turns do not match each other. The ambiguous
  // keyless alias must not bridge them: the conflicting turns stay separate,
  // and the alias folds into the first (earliest) group it matched, keeping
  // its fresh text under that group's key.
  {
    name: "mergeOlderItemPage keeps conflicting transcript keys apart when a keyless alias bridges them",
    olderCursor: true,
    freshTurns: [
      wireTurn(
        "turn-U",
        [
          {
            id: "shared-id",
            turnId: "turn-U",
            type: "agentMessage",
            text: "fresh text",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    pageTurns: [
      wireTurn(
        "turn-A",
        [
          {
            id: "shared-id",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { usage: { inputTokens: 10 }, itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "shared-id",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { usage: { inputTokens: 20 }, itemsView: "fragment" },
      ),
    ],
    expectedTurns: [
      { usage: { inputTokens: 10 }, keys: ["key-a"] },
      { usage: { inputTokens: 20 }, keys: ["key-b"] },
    ],
    expectedAlias: { id: "shared-id", text: "fresh text" },
  },
  // The bridge need not be the group a keyless alias lands in first. Here the
  // target turn carries one keyed identity (`w`/`key-w`), a keyless alias also
  // shares the id of two OTHER turns that conflict with each other (`z` under
  // `key-a` and `key-b`). Neither conflicting turn disagrees with the target, so
  // a guard that only compares each candidate with the target absorbs both and
  // re-introduces the bridge; the guard must check each candidate against the
  // group as it grows, so `key-a` and `key-b` still never share a turn.
  {
    name: "mergeOlderItemPage keeps two mutually conflicting keys apart when a keyless alias touches a neutral third turn",
    olderCursor: true,
    freshTurns: [
      wireTurn(
        "turn-F",
        [
          {
            id: "w",
            transcriptKey: "key-w",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh w",
            status: "completed",
          },
          {
            id: "z",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh z",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    pageTurns: [
      wireTurn(
        "turn-T",
        [
          {
            id: "w",
            transcriptKey: "key-w",
            turnId: "turn-T",
            type: "agentMessage",
            text: "older w",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-A",
        [
          {
            id: "z",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "z",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    expectedKeys: [["key-w", "key-a"], ["key-b"]],
  },
  // The alias can also arrive FIRST. With an older page ordered alias, key-a,
  // key-b, the alias forms its own group and each later keyed fragment matches
  // ONLY that group (the two keyed fragments do not match each other), so a
  // guard applied only to the absorbed candidates never runs. The incoming
  // fragment must be checked against the group it is about to join, so the two
  // keys still never share a turn.
  {
    name: "mergeOlderItemPage keeps conflicting keys apart when the keyless alias arrives before them",
    olderCursor: true,
    freshTurns: [],
    pageTurns: [
      wireTurn(
        "turn-K",
        [
          {
            id: "shared-id",
            turnId: "turn-K",
            type: "agentMessage",
            text: "older keyless",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-A",
        [
          {
            id: "shared-id",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "shared-id",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    expectedKeys: [["key-a"], ["key-b"]],
  },
  // A fragment that conflicts with the FIRST matching group may still fold into
  // a later compatible one. Refusing outright leaves a shared keyless item
  // standing twice — the exact duplication coalescing exists to remove — and
  // makes the result depend on group insertion order.
  {
    name: "mergeOlderItemPage folds an alias into a later compatible turn instead of leaving a duplicate",
    olderCursor: false,
    freshTurns: [
      wireTurn(
        "turn-F",
        [
          { id: "a", turnId: "turn-F", type: "agentMessage", text: "fresh a", status: "completed" },
          { id: "b", turnId: "turn-F", type: "agentMessage", text: "fresh b", status: "completed" },
          {
            id: "p",
            transcriptKey: "key-f",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh p",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    pageTurns: [
      wireTurn(
        "turn-G0",
        [
          { id: "a", turnId: "turn-G0", type: "agentMessage", text: "older a", status: "completed" },
          {
            id: "p",
            transcriptKey: "key-g",
            turnId: "turn-G0",
            type: "agentMessage",
            text: "older p",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-G1",
        [{ id: "b", turnId: "turn-G1", type: "agentMessage", text: "older b", status: "completed" }],
        { itemsView: "fragment" },
      ),
    ],
    expectedTurnCount: 2,
    expectedFoldedIds: ["a", "b", "p"],
    expectedKeptIds: ["a", "p"],
  },
];

test.each(conflictingKeyRows)("$name", (row) => {
  const model = row.olderCursor ? testHydrateOlder({ turns: row.freshTurns }) : testHydrate({ turns: row.freshTurns });
  const result = mergeOlderItemPage(model, { data: row.pageTurns, nextCursor: "cursor_0" });

  if (row.expectedTurns) {
    // Two turns, one key each: key-a and key-b never share a turn.
    expect(
      result.turns.map((turn) => ({
        usage: turn.usage,
        keys: turn.items.map((item) => item.transcriptKey),
      })),
    ).toEqual(row.expectedTurns);
  }
  if (row.expectedAlias) {
    // The keyless alias still folds into the turn it matched: its fresh text
    // wins under that turn's key rather than surviving as a third turn.
    expect(result.turns[0]?.items[0]).toMatchObject(row.expectedAlias);
  }
  if (row.expectedKeys) {
    expect(result.turns.map((turn) => turn.items.map((item) => item.transcriptKey))).toEqual(row.expectedKeys);
  }
  if (row.expectedTurnCount !== undefined) {
    // F conflicts with G0 (p: key-f vs key-g) but not G1, so it folds into G1:
    // `a` and `b` are not each left standing in their own separate turn.
    expect(result.turns).toHaveLength(row.expectedTurnCount);
  }
  if (row.expectedFoldedIds) {
    const folded = result.turns.find((turn) => turn.items.some((item) => item.transcriptKey === "key-f"));
    expect(folded?.items.map((item) => item.id).sort()).toEqual(row.expectedFoldedIds);
  }
  if (row.expectedKeptIds) {
    const kept = result.turns.find((turn) => turn.items.some((item) => item.transcriptKey === "key-g"));
    expect(kept?.items.map((item) => item.id).sort()).toEqual(row.expectedKeptIds);
  }
});

// A keyless alias matches a keyed item by id, so a live keyless fragment
// sharing an item id with two historical fragments whose supplied transcript
// keys differ would match BOTH — and the coalescing group merge would bridge
// the two recorded turns into one, combining their items and turn payloads,
// even though the two keyed turns do not match each other. The ambiguous
// keyless alias must not bridge them: the conflicting turns stay separate,
// and the alias folds into the first (earliest) group it matched, keeping
// its fresh text under that group's key.
test("mergeOlderItemPage keeps conflicting transcript keys apart when a keyless alias bridges them", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn(
        "turn-U",
        [
          {
            id: "shared-id",
            turnId: "turn-U",
            type: "agentMessage",
            text: "fresh text",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "turn-A",
        [
          {
            id: "shared-id",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { usage: { inputTokens: 10 }, itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "shared-id",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { usage: { inputTokens: 20 }, itemsView: "fragment" },
      ),
    ],
    nextCursor: "cursor_0",
  });

  // Two turns, one key each: key-a and key-b never share a turn.
  expect(
    result.turns.map((turn) => ({
      usage: turn.usage,
      keys: turn.items.map((item) => item.transcriptKey),
    })),
  ).toEqual([
    { usage: { inputTokens: 10 }, keys: ["key-a"] },
    { usage: { inputTokens: 20 }, keys: ["key-b"] },
  ]);
  // The keyless alias still folds into the turn it matched: its fresh text
  // wins under that turn's key rather than surviving as a third turn.
  expect(result.turns[0]?.items[0]).toMatchObject({ id: "shared-id", text: "fresh text" });
});

// The bridge need not be the group a keyless alias lands in first. Here the
// target turn carries one keyed identity (`w`/`key-w`), a keyless alias also
// shares the id of two OTHER turns that conflict with each other (`z` under
// `key-a` and `key-b`). Neither conflicting turn disagrees with the target, so
// a guard that only compares each candidate with the target absorbs both and
// re-introduces the bridge; the guard must check each candidate against the
// group as it grows, so `key-a` and `key-b` still never share a turn.
test("mergeOlderItemPage keeps two mutually conflicting keys apart when a keyless alias touches a neutral third turn", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn(
        "turn-F",
        [
          {
            id: "w",
            transcriptKey: "key-w",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh w",
            status: "completed",
          },
          {
            id: "z",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh z",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "turn-T",
        [
          {
            id: "w",
            transcriptKey: "key-w",
            turnId: "turn-T",
            type: "agentMessage",
            text: "older w",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-A",
        [
          {
            id: "z",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "z",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    nextCursor: "cursor_0",
  });

  expect(result.turns.map((turn) => turn.items.map((item) => item.transcriptKey))).toEqual([
    ["key-w", "key-a"],
    ["key-b"],
  ]);
});

// The alias can also arrive FIRST. With an older page ordered alias, key-a,
// key-b, the alias forms its own group and each later keyed fragment matches
// ONLY that group (the two keyed fragments do not match each other), so a
// guard applied only to the absorbed candidates never runs. The incoming
// fragment must be checked against the group it is about to join, so the two
// keys still never share a turn.
test("mergeOlderItemPage keeps conflicting keys apart when the keyless alias arrives before them", () => {
  const model = testHydrateOlder({ turns: [] });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "turn-K",
        [
          {
            id: "shared-id",
            turnId: "turn-K",
            type: "agentMessage",
            text: "older keyless",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-A",
        [
          {
            id: "shared-id",
            transcriptKey: "key-a",
            turnId: "turn-A",
            type: "agentMessage",
            text: "older A",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-B",
        [
          {
            id: "shared-id",
            transcriptKey: "key-b",
            turnId: "turn-B",
            type: "agentMessage",
            text: "older B",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
    nextCursor: "cursor_0",
  });

  expect(result.turns.map((turn) => turn.items.map((item) => item.transcriptKey))).toEqual([["key-a"], ["key-b"]]);
});

// A fragment that conflicts with the FIRST matching group may still fold into
// a later compatible one. Refusing outright leaves a shared keyless item
// standing twice — the exact duplication coalescing exists to remove — and
// makes the result depend on group insertion order.
test("mergeOlderItemPage folds an alias into a later compatible turn instead of leaving a duplicate", () => {
  const model = testHydrate({
    turns: [
      wireTurn(
        "turn-F",
        [
          { id: "a", turnId: "turn-F", type: "agentMessage", text: "fresh a", status: "completed" },
          { id: "b", turnId: "turn-F", type: "agentMessage", text: "fresh b", status: "completed" },
          {
            id: "p",
            transcriptKey: "key-f",
            turnId: "turn-F",
            type: "agentMessage",
            text: "fresh p",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "turn-G0",
        [
          { id: "a", turnId: "turn-G0", type: "agentMessage", text: "older a", status: "completed" },
          {
            id: "p",
            transcriptKey: "key-g",
            turnId: "turn-G0",
            type: "agentMessage",
            text: "older p",
            status: "completed",
          },
        ],
        { itemsView: "fragment" },
      ),
      wireTurn(
        "turn-G1",
        [{ id: "b", turnId: "turn-G1", type: "agentMessage", text: "older b", status: "completed" }],
        { itemsView: "fragment" },
      ),
    ],
    nextCursor: "cursor_0",
  });

  // F conflicts with G0 (p: key-f vs key-g) but not G1, so it folds into G1:
  // `a` and `b` are not each left standing in their own separate turn.
  expect(result.turns).toHaveLength(2);
  const folded = result.turns.find((turn) => turn.items.some((item) => item.transcriptKey === "key-f"));
  expect(folded?.items.map((item) => item.id).sort()).toEqual(["a", "b", "p"]);
  const kept = result.turns.find((turn) => turn.items.some((item) => item.transcriptKey === "key-g"));
  expect(kept?.items.map((item) => item.id).sort()).toEqual(["a", "p"]);
});

test("mergeOlderItemPage position-orders the final items when pages arrive out of chronology", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "current-earlier",
            transcriptKey: "key-1",
            position: { entry: 1, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "current earlier position",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });
  const result = mergeOlderItemPage(model, {
    data: [
      wireTurn(
        "shared-turn",
        [
          {
            id: "arrived-later",
            transcriptKey: "key-3",
            position: { entry: 3, item: 0 },
            turnId: "shared-turn",
            type: "agentMessage",
            text: "later position arrived on older request",
          },
        ],
        { itemsView: "fragment" },
      ),
    ],
  });

  expect(result.turns[0]?.items.map((item) => item.transcriptKey)).toEqual(["key-1", "key-3"]);
});

test("mergeOlderItemPage preserves unmatched results and folds a result-only turn only after its call arrives", () => {
  const model = testHydrate();
  const resultOnly = wireTurn("result-turn", [
    {
      id: "item_tool_result_orphan",
      transcriptKey: "result-key",
      position: { entry: 1, item: 1 },
      turnId: "result-turn",
      type: "commandExecution",
      callId: "orphan-call",
      output: "orphan output",
      status: "completed",
    },
  ]);
  const visible = mergeOlderItemPage(model, { data: [resultOnly], nextCursor: "cursor_0" });
  expect(visible.turns).toHaveLength(1);
  expect(visible.turns[0]?.items[0]?.output).toBe("orphan output");

  const withCall = mergeOlderItemPage(visible, {
    data: [
      wireTurn("call-turn", [
        {
          id: "item_tool_call_orphan",
          transcriptKey: "call-key",
          position: { entry: 0, item: 1 },
          turnId: "call-turn",
          type: "commandExecution",
          callId: "orphan-call",
          argumentsJson: "{}",
          status: "inProgress",
        },
      ]),
    ],
    nextCursor: "cursor_done",
  });
  expect(withCall.turns).toHaveLength(1);
  expect(withCall.turns[0]?.items).toHaveLength(1);
  expect(withCall.turns[0]?.items[0]).toMatchObject({
    id: "item_tool_call_orphan",
    argumentsJSON: "{}",
    output: "orphan output",
    status: "completed",
  });
});

// The hub says "this item's output images are gone" with an explicit [] on the
// item frame (appwire.ThreadItem.OutputImages is omitzero for exactly this). An
// absent field still means "this frame says nothing", where the other side's
// list is the only one anybody has.
test("an explicit empty outputImages list removes the images an older page still carries", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn("turn_1", [
        {
          id: "live-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "commandExecution",
          callId: "call_1",
          outputImages: [],
          status: "completed",
        },
      ]),
    ],
  });
  expect(itemAt(turnAt(model, 0), 0).outputImages).toEqual([]);

  const merged = mergeOlderItemPage(model, {
    data: [
      wireTurn("turn_1", [
        {
          id: "old-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "commandExecution",
          callId: "call_1",
          outputImages: [{ url: "stale-image", source: "tool-result" }],
          status: "completed",
        },
      ]),
    ],
    nextCursor: "cursor_0",
  });
  expect(itemAt(turnAt(merged, 0), 0).outputImages).toEqual([]);
});

test("an absent outputImages field keeps the images the other page carries", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn("turn_1", [
        {
          id: "live-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "commandExecution",
          callId: "call_1",
          status: "completed",
        },
      ]),
    ],
  });
  expect(itemAt(turnAt(model, 0), 0).outputImages).toBeUndefined();

  const merged = mergeOlderItemPage(model, {
    data: [
      wireTurn("turn_1", [
        {
          id: "old-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "commandExecution",
          callId: "call_1",
          outputImages: [{ url: "kept-image", source: "tool-result" }],
          status: "completed",
        },
      ]),
    ],
    nextCursor: "cursor_0",
  });
  expect(itemAt(turnAt(merged, 0), 0).outputImages).toEqual([{ src: "kept-image", source: "tool-result" }]);
});

// Output images: see appwire.MergeOutputImages; input images: see appwire.MergeInputImages.
test("an empty input images list never erases the images an older page carries", () => {
  const model = testHydrateOlder({
    turns: [
      wireTurn("turn_1", [
        {
          id: "live-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "userMessage",
          text: "look at this",
          images: [],
          status: "completed",
        },
      ]),
    ],
  });

  const merged = mergeOlderItemPage(model, {
    data: [
      wireTurn("turn_1", [
        {
          id: "old-k0",
          transcriptKey: "k0",
          position: { entry: 1, item: 1 },
          turnId: "turn_1",
          type: "userMessage",
          text: "look at this",
          images: [{ type: "image", mediaType: "image/png", data: "aGk=", name: "shot.png" }],
          status: "completed",
        },
      ]),
    ],
    nextCursor: "cursor_0",
  });
  const images = itemAt(turnAt(merged, 0), 0).images;
  expect(images).toHaveLength(1);
});

// --- prependOlderTurns edge case (line 307) ---
test("prependOlderTurns keeps an unmatched item in the turn", () => {
  // This exercises the items.push(item) path in mergeToolCallsByCallId
  // when an item from the older turn has no tool call/result pattern.
  // The response uses ThreadTurnsListResponse with .data as wire turns.
  const oldTurn = wireTurn("old_turn", [{ id: "old_item", type: "message", text: "old message" }]);
  const currentTurn: TurnModel = { id: "current", status: "completed", items: [] };
  const model = testHydrate();
  const result = prependOlderTurns({ ...model, turns: [currentTurn] }, { data: [oldTurn], nextCursor: undefined });
  expect(result.turns.map((turn) => turn.id)).toEqual(["old_turn", "current"]);
  expect(result.turns[0]).toMatchObject({
    id: "old_turn",
    status: "completed",
    items: [{ id: "old_item", type: "message", text: "old message" }],
  });
  expect(result.turns[1]).toBe(currentTurn);
});
